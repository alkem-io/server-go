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
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

const knowledgeRefreshStatusQuery = `query($id:UUID!){agentKnowledgeRefresh(id:$id){lastCompletedAt inProgress}}`

const refreshKnowledgeMutation = `mutation($id:UUID!){refreshAgentKnowledge(id:$id){id}}`

// ingestionAgent creates a contributor in the admin's account and makes the admin a manager of that account.
func ingestionAgent(t *testing.T, f *documentFixture, engine, source string, selected *uuid.UUID) uuid.UUID {
	t.Helper()
	var agent uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (create_agent_graph(
  (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),NULL,'Ingestion contributor',
  $2,'{}',$3,$4,p_created_by=>$1)->>'agent_id')::uuid`, f.admin, engine, source, selected).Scan(&agent))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role)
  SELECT $1,id,'admin' FROM entity WHERE parent_id=$1 AND entity_type='account' ON CONFLICT DO NOTHING`, f.admin)
	require.NoError(t, err)
	return agent
}

// refreshInvocation writes the row a refresh in the given state leaves for the status read.
func refreshInvocation(t *testing.T, f *documentFixture, agent uuid.UUID, status string) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), `INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,status)
 SELECT gen_random_uuid(),$1,$2,'ingest',$1,e.parent_id,$3 FROM entity e WHERE e.id=$1`, agent, f.admin, status)
	require.NoError(t, err)
}

// refreshCompleted stamps the contributor's persona as a successful refresh does.
func refreshCompleted(t *testing.T, f *documentFixture, agent uuid.UUID) *time.Time {
	t.Helper()
	var stamp *time.Time
	require.NoError(t, f.pool.QueryRow(t.Context(), `UPDATE ai_persona p SET knowledge_ingested_at=now()
 FROM agent a WHERE a.id=$1 AND p.id=a.ai_persona_id RETURNING p.knowledge_ingested_at`, agent).Scan(&stamp))
	require.NotNil(t, stamp)
	return stamp
}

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

// requireRefused expects one refusal with the given code and no data.
func requireRefused(t *testing.T, f *documentFixture, actor uuid.UUID, query string, id uuid.UUID, code string) {
	t.Helper()
	response := f.graphql(t, t.Context(), actor, query, map[string]any{"id": id})
	var answer fileAnswer
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
	require.Equal(t, []string{code}, answer.codes(), response.Body.String())
	require.JSONEq(t, `null`, string(answer.Data))
}

func TestAgentKnowledgeRefreshAccess(t *testing.T) {
	f := newDocumentFixture(t)
	agent := ingestionAgent(t, f, "guidance", "none", nil)
	stamp := refreshCompleted(t, f, agent)
	both := []string{knowledgeRefreshStatusQuery, refreshKnowledgeMutation}
	// A contributor the caller cannot see is not found, for the status and for the refresh alike.
	for _, query := range both {
		requireRefused(t, f, f.outsider, query, agent, "NOT_FOUND")
	}
	requireRefused(t, f, entity.AnonymousActorID, knowledgeRefreshStatusQuery, agent, "NOT_FOUND")
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'virtual_contributor','who_may_read',ROW('string',NULL,NULL,'everyone')::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, agent)
	require.NoError(t, err)
	// A contributor's public profile does not grant management status access.
	var profile struct{ Node struct{ ID uuid.UUID } }
	require.Empty(t, f.call(t, f.outsider, `query($id:UUID!){node(id:$id){id}}`, map[string]any{"id": agent}, &profile))
	require.Equal(t, agent, profile.Node.ID)
	for _, query := range both {
		requireRefused(t, f, f.outsider, query, agent, "FORBIDDEN")
	}
	requireRefreshStamp(t, stamp, false, readRefreshStatus(t, f, agent))
	_, err = f.pool.Exec(t.Context(), `DELETE FROM credential WHERE actor_id=$1 AND resource_id=(SELECT parent_id FROM entity WHERE id=$2) AND role::text='admin'`, f.admin, agent)
	require.NoError(t, err)
	for _, query := range both {
		requireRefused(t, f, f.admin, query, agent, "FORBIDDEN")
	}
	for _, id := range []uuid.UUID{uuid.New(), f.admin, f.coreActor} {
		require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.admin, knowledgeRefreshStatusQuery, map[string]any{"id": id}, new(any)))
	}
	var queued int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM ai_invocation WHERE agent_id=$1`, agent).Scan(&queued))
	require.Zero(t, queued, "a refused refresh queues nothing")
}

func TestAgentKnowledgeRefreshRequiresReadableSource(t *testing.T) {
	f := newDocumentFixture(t)
	var hidden uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Hidden source','{"allow_subspaces":false,"allow_callouts":true,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "hidden-source-"+uuid.NewString(), f.outsider).Scan(&hidden))

	// The manager may update the contributor but cannot read the space it answers from.
	blocked := ingestionAgent(t, f, "openai-assistant", "space", &hidden)
	response := f.graphql(t, t.Context(), f.admin, refreshKnowledgeMutation, map[string]any{"id": blocked})
	var denied fileAnswer
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &denied))
	require.Equal(t, []string{"NOT_FOUND"}, denied.codes(), response.Body.String())
	require.NotContains(t, response.Body.String(), hidden.String())

	// With a readable source both checks pass and the refusal is the engine's, not an authorization answer.
	admitted := ingestionAgent(t, f, "openai-assistant", "space", &f.space)
	response = f.graphql(t, t.Context(), f.admin, refreshKnowledgeMutation, map[string]any{"id": admitted})
	var unsupported fileAnswer
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &unsupported))
	require.Len(t, unsupported.Errors, 1, response.Body.String())
	require.Equal(t, "This contributor engine does not support knowledge refresh.", unsupported.Errors[0].Message)

	var queued int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM ai_invocation WHERE agent_id=ANY($1)`, []uuid.UUID{blocked, admitted}).Scan(&queued))
	require.Zero(t, queued, "neither refusal queues a refresh")
}

func TestAgentKnowledgeRefreshIsolationAndBudget(t *testing.T) {
	f := documentFixtureWithSQLStats(t, true)
	agent := ingestionAgent(t, f, "guidance", "none", nil)
	other := ingestionAgent(t, f, "guidance", "none", nil)
	refreshInvocation(t, f, other, "pending")
	require.Equal(t, refreshStatus{}, readRefreshStatus(t, f, agent), "another contributor's pending refresh is unrelated")
	refreshInvocation(t, f, other, "running")
	require.Equal(t, refreshStatus{}, readRefreshStatus(t, f, agent), "another contributor's running refresh is unrelated")
	refreshCompleted(t, f, other)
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
	stamp := refreshCompleted(t, f, agent)
	requireRefreshStamp(t, stamp, false, readRefreshStatus(t, f, agent))

	refreshInvocation(t, f, agent, "pending")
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
