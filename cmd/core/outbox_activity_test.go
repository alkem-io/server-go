package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestCoreMaterializesSubspaceActivityFromGraphQLThroughJetStream(t *testing.T) {
	// Serial: starts its own service containers.
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	logger := zaptest.NewLogger(t)
	source := pgscope.New(pool)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	const outboxKind, activityKind = "activity.subspace.created.v1", "subspace-created"
	cfg := &config.Config{CapabilityConsumerBackoff: []time.Duration{30 * time.Second}}
	cfg.Bootstrap.DefaultFlowStates = []string{"Backlog", "Done"}
	cfg.Public.KratosPublicBaseURL = "https://example.test/ory/kratos/public"
	cfg.Public.Boot.AuthProviders = []string{}
	cfg.Public.Boot.Links = []byte(`[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]`)
	configureCoreNotificationFixture(t, cfg, "")
	services, err := buildSpacesServices(ctx, pool, store, cfg, logger)
	require.NoError(t, err)
	require.NoError(t, services.bootstrap(ctx, store, cfg, logger))
	system := app.WithActor(ctx, app.ActorContext{Requester: services.CoreServiceActor, Effective: services.CoreServiceActor})

	var actor, parent uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='space' AND handle='eco1'`).Scan(&parent))
	_, err = pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('boolean',true,NULL,NULL)::authz_scalar
		WHERE entity_id=$1 AND fact_id='allow_subspaces'`, parent)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,'activity-witness@example.test','Activity','Witness','Activity witness')->>'user_id')::uuid`).Scan(&actor))
	require.NoError(t, services.SpaceCreate.AssignRole(system, services.CoreServiceActor, actor, parent, "member"))
	handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: services.Services}, Directives: resolver.Directives(),
	}), false, false)
	post := func(ctx context.Context, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor}), http.MethodPost, "/graphql", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res
	}

	var guidance uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT entity_id FROM entity_marker WHERE name='CHAT_GUIDANCE'`).Scan(&guidance))
	pointers := post(ctx, []byte(`{"query":"query NativeGuidancePointer {config{pointers{guidanceVirtualContributor}}}"}`))
	var public struct {
		Data   json.RawMessage
		Errors []any
	}
	require.NoError(t, json.Unmarshal(pointers.Body.Bytes(), &public))
	require.Empty(t, public.Errors)
	require.JSONEq(t, `{"config":{"pointers":{"guidanceVirtualContributor":"`+guidance.String()+`"}}}`, string(public.Data))

	createChild := func(ctx context.Context, name string) uuid.UUID {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"query": `mutation($input:CreateSpaceInput!){createSpace(input:$input){node{id}}}`,
			"variables": map[string]any{"input": map[string]any{"parent": parent,
				"blueprint": map[string]any{"v": 1, "root": "s", "nodes": []any{
					map[string]any{"key": "s", "parent": nil, "type": "space", "profile": map[string]any{"display_name": name}},
				}}}}})
		require.NoError(t, err)
		response := post(ctx, payload)
		var creation struct {
			Data struct {
				CreateSpace struct{ Node struct{ ID uuid.UUID } }
			}
			Errors []any
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &creation))
		require.Empty(t, creation.Errors)
		child := creation.Data.CreateSpace.Node.ID
		require.NotEqual(t, uuid.Nil, child)
		return child
	}

	// Simulate a publish whose database write-back was lost. This activity kind has no broker TTL.
	stale := createChild(ctx, "Expired activity child")
	var delivery app.OutboxMessage
	require.NoError(t, pool.QueryRow(ctx, `UPDATE outbox SET created_at=now()-interval '8 days' WHERE kind=$1 AND aggregate_id=$2
 RETURNING id,kind,aggregate_id,payload,created_at,redelivery`, outboxKind, stale).Scan(
		&delivery.ID, &delivery.Kind, &delivery.AggregateID, &delivery.Payload, &delivery.CreatedAt, &delivery.Redelivery))
	broker := testBroker(t, runtimeStartupNATS(t))
	require.NoError(t, broker.Publish(ctx, delivery))
	_, err = store.PublishBatch(system, 100, broker.Publish)
	require.NoError(t, err)
	var abandoned bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM outbox WHERE id=$1)`, delivery.ID).Scan(&abandoned))
	require.True(t, abandoned, "the relay abandons the expired unpublished source")

	require.NoError(t, serveWithOutbox(system, store, services.outbox, broker, logger, func(ctx context.Context) error {
		child := createChild(ctx, "Activity child")
		var fact int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind=$1 AND aggregate_id=$2`, outboxKind, child).Scan(&fact))
		require.Equal(t, 1, fact)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			var count int
			err := pool.QueryRow(ctx, `SELECT count(*) FROM activity WHERE type=$1 AND subject_id=$2`, activityKind, child).Scan(&count)
			if assert.NoError(c, err) {
				assert.Equal(c, 1, count)
			}
		}, 8*time.Second, 25*time.Millisecond)
		payload, err := json.Marshal(map[string]any{"query": `query($parent:UUID!,$types:[String!]){activity(space:$parent,mine:true,types:$types){edges{node{subject{id}}}}}`,
			"variables": map[string]any{"parent": parent, "types": []string{activityKind}}})
		require.NoError(t, err)
		var feed struct {
			Data   json.RawMessage
			Errors []any
		}
		require.NoError(t, json.Unmarshal(post(ctx, payload).Body.Bytes(), &feed))
		require.Empty(t, feed.Errors)
		require.JSONEq(t, `{"activity":{"edges":[{"node":{"subject":{"id":"`+child.String()+`"}}}]}}`, string(feed.Data))
		return nil
	}))
}
