package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
	"github.com/vektah/gqlparser/v2/validator"
	"github.com/vektah/gqlparser/v2/validator/rules"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

const knowledgeRefreshStatusQuery = `query($id:UUID!){agentKnowledgeRefresh(id:$id){lastCompletedAt inProgress}}`

func TestAgentKnowledgeRefreshSchema(t *testing.T) {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	document, err := parser.ParseQuery(&ast.Source{Input: knowledgeRefreshStatusQuery})
	require.NoError(t, err)
	require.Empty(t, validator.ValidateWithRules(schema, document, rules.NewDefaultRules()))
	result := schema.Types["AgentKnowledgeRefreshResult"]
	require.NotNil(t, result)
	require.Len(t, result.Fields, 2)
	require.Equal(t, "DateTime", result.Fields.ForName("lastCompletedAt").Type.String())
	require.Equal(t, "Boolean!", result.Fields.ForName("inProgress").Type.String())
	require.Nil(t, schema.Types["Agent"].Fields.ForName("knowledgeIngestedAt"))
}

type refreshStatus struct {
	LastCompletedAt *time.Time
	InProgress      bool
}

func readRefreshStatus(t *testing.T, f *documentFixture, agent uuid.UUID) refreshStatus {
	t.Helper()
	var result struct{ AgentKnowledgeRefresh refreshStatus }
	require.Empty(t, f.call(t, f.admin, knowledgeRefreshStatusQuery, map[string]any{"id": agent}, &result))
	return result.AgentKnowledgeRefresh
}

func requireRefreshStamp(t *testing.T, stamp *time.Time, pending bool, status refreshStatus) {
	t.Helper()
	require.Equal(t, pending, status.InProgress)
	require.NotNil(t, status.LastCompletedAt)
	require.True(t, stamp.Equal(*status.LastCompletedAt), "want completed at %v, got %v", *stamp, *status.LastCompletedAt)
}

func TestAgentKnowledgeRefreshStatus(t *testing.T) {
	for _, engine := range []string{"guidance", "expert"} {
		t.Run(engine, func(t *testing.T) {
			f := newDocumentFixture(t)
			source := "owned"
			if engine == "guidance" {
				source = "none"
			}
			agent := ingestionAgent(t, f, engine, source, nil)
			require.Equal(t, refreshStatus{}, readRefreshStatus(t, f, agent))

			ref := ingestionRefresh(t, f, agent)[0]
			require.Equal(t, refreshStatus{InProgress: true}, readRefreshStatus(t, f, agent))
			var status string
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT status FROM ai_invocation WHERE id=$1`, ref.InvocationID).Scan(&status))
			require.Equal(t, "pending", status, "reading status must not start work")
			ingestionHTTPInput(t, f.services.vcIngestions, ref)
			require.Equal(t, refreshStatus{InProgress: true}, readRefreshStatus(t, f, agent))
			require.NoError(t, f.services.vcIngestions.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
			stamp := ingestionStamp(t, f, agent)
			require.NotNil(t, stamp)

			requireRefreshStamp(t, stamp, false, readRefreshStatus(t, f, agent))

			retry := ingestionRefresh(t, f, agent)[0]
			requireRefreshStamp(t, stamp, true, readRefreshStatus(t, f, agent))
			ingestionHTTPInput(t, f.services.vcIngestions, retry)
			requireRefreshStamp(t, stamp, true, readRefreshStatus(t, f, agent))
			require.NoError(t, f.services.vcIngestions.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: retry, Version: 1, Failed: true}))
			requireRefreshStamp(t, stamp, false, readRefreshStatus(t, f, agent))

			// A previous success remains visible after selecting a different source.
			require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$source:UUID!){updateAgent(id:$id,knowledge:$source){id}}`, map[string]any{"id": agent, "source": f.space}, new(any)))
			requireRefreshStamp(t, stamp, false, readRefreshStatus(t, f, agent))
		})
	}
}

func TestAgentKnowledgeRefreshAccess(t *testing.T) {
	f := newDocumentFixture(t)
	agent := ingestionAgent(t, f, "guidance", "none", nil)
	ref := ingestionRefresh(t, f, agent)[0]
	ingestionHTTPInput(t, f.services.vcIngestions, ref)
	require.NoError(t, f.services.vcIngestions.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
	for _, actor := range []uuid.UUID{f.outsider, entity.AnonymousActorID} {
		response := f.graphql(t, t.Context(), actor, knowledgeRefreshStatusQuery, map[string]any{"id": agent})
		var answer fileAnswer
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
		require.Equal(t, []string{"NOT_FOUND"}, answer.codes())
		require.JSONEq(t, `null`, string(answer.Data))
	}
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'virtual_contributor','who_may_read',ROW('string',NULL,NULL,'everyone')::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, agent)
	require.NoError(t, err)
	// A contributor's public profile does not grant management status access.
	var profile struct{ Node struct{ ID uuid.UUID } }
	require.Empty(t, f.call(t, f.outsider, `query($id:UUID!){node(id:$id){id}}`, map[string]any{"id": agent}, &profile))
	require.Equal(t, agent, profile.Node.ID)
	for _, query := range []string{knowledgeRefreshStatusQuery, refreshKnowledgeMutation} {
		require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, query, map[string]any{"id": agent}, new(any)))
	}
	require.NotNil(t, readRefreshStatus(t, f, agent).LastCompletedAt)
	_, err = f.pool.Exec(t.Context(), `DELETE FROM credential WHERE actor_id=$1 AND resource_id=(SELECT parent_id FROM entity WHERE id=$2) AND role::text='admin'`, f.admin, agent)
	require.NoError(t, err)
	for _, query := range []string{knowledgeRefreshStatusQuery, refreshKnowledgeMutation} {
		response := f.graphql(t, t.Context(), f.admin, query, map[string]any{"id": agent})
		var answer fileAnswer
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
		require.Equal(t, []string{"FORBIDDEN"}, answer.codes())
		require.JSONEq(t, `null`, string(answer.Data))
	}
	for _, id := range []uuid.UUID{uuid.New(), f.admin, f.coreActor} {
		require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.admin, knowledgeRefreshStatusQuery, map[string]any{"id": id}, new(any)))
	}
}

func TestAgentKnowledgeRefreshIsolationAndBudget(t *testing.T) {
	f := documentFixtureWithSQLStats(t, true)
	agent := ingestionAgent(t, f, "guidance", "none", nil)
	other := ingestionAgent(t, f, "guidance", "none", nil)
	otherRef := ingestionRefresh(t, f, other)[0]
	require.Equal(t, refreshStatus{}, readRefreshStatus(t, f, agent), "another contributor's pending refresh is unrelated")
	ingestionHTTPInput(t, f.services.vcIngestions, otherRef)
	require.Equal(t, refreshStatus{}, readRefreshStatus(t, f, agent), "another contributor's running refresh is unrelated")
	require.NoError(t, f.services.vcIngestions.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: otherRef, Version: 1}))
	require.Equal(t, refreshStatus{}, readRefreshStatus(t, f, agent), "another persona's success is unrelated")
	// Query activity and completed ingestion history cannot make a refresh active.
	_, err := f.pool.Exec(t.Context(), `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,status)
 SELECT gen_random_uuid(),$1,$2,'query',$1,e.parent_id,s.status FROM entity e
 CROSS JOIN (VALUES('pending'),('running')) s(status) WHERE e.id=$1`, agent, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,status)
 SELECT gen_random_uuid(),$1,$2,'ingest',$1,e.parent_id,CASE WHEN n%2=0 THEN 'done' ELSE 'failed' END
 FROM entity e CROSS JOIN generate_series(1,1000) n WHERE e.id=$1`, agent, f.admin)
	require.NoError(t, err)
	require.Equal(t, refreshStatus{}, readRefreshStatus(t, f, agent))
	ref := ingestionRefresh(t, f, agent)[0]
	ingestionHTTPInput(t, f.services.vcIngestions, ref)
	require.NoError(t, f.services.vcIngestions.Complete(t.Context(), app.VCIngestionCompletion{VCIngestionRef: ref, Version: 1}))
	stamp := ingestionStamp(t, f, agent)
	require.NotNil(t, stamp)

	ingestionRefresh(t, f, agent)
	testkit.AnalyzeBeforeBudget(t, f.serving)
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range testkit.BudgetWarmups + testkit.BudgetMeasurements {
		start := time.Now()
		response := f.graphql(t, t.Context(), f.admin, knowledgeRefreshStatusQuery, map[string]any{"id": agent})
		elapsed := time.Since(start)
		var answer struct {
			Data       struct{ AgentKnowledgeRefresh refreshStatus }
			Errors     []json.RawMessage
			Extensions struct{ SQLQueries, SQLControls int }
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
		require.Empty(t, answer.Errors, response.Body.String())
		requireRefreshStamp(t, stamp, true, answer.Data.AgentKnowledgeRefresh)
		require.Equal(t, 3, answer.Extensions.SQLQueries, "one actor bind, one batched verdict and one status read")
		require.Equal(t, 2, answer.Extensions.SQLControls, "authorization and status share one read transaction")
		samples = append(samples, testkit.BudgetSample{SQLQueries: answer.Extensions.SQLQueries, SQLControls: answer.Extensions.SQLControls, Elapsed: elapsed})
	}
	testkit.AssertBudget(t, knowledgeRefreshStatusQuery, "manager status with completed history, unrelated query activity and a pending refresh", samples)
}
