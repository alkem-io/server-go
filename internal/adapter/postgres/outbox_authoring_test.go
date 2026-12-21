package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestEnqueueStampsSubjectAuthoringOverCallerValue(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	mirror := testkit.DeclareOutbox(t, ctx, pool, "fixture", "command", false, "fixture.authoring.v1")
	registry, err := LoadRegistry(ctx, pgscope.New(pool), mirror, consumers.Core(ctx, t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.NoError(t, err)
	configuration := pool.Config()
	configuration.ConnConfig.Tracer = SQLTracer{}
	traced, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	testkit.RequireSchema(t, context.Background(), traced)
	t.Cleanup(traced.Close)
	store := NewStore(pgscope.New(traced), deploymentconfig.DefaultCorePolicy())
	store.SetRegistry(registry)
	actor := createTestUser(t, ctx, pool, "authoring-"+uuid.NewString(), uuid.NewString()+"@example.test")
	ctx = app.WithActor(ctx, app.ActorContext{Requester: actor.UserID, Effective: actor.UserID})
	var catalog, body uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `WITH e AS MATERIALIZED(SELECT create_entity_with_profile('template',platform_id(),$1,'Routing catalog',NULL,NULL,$2) id) INSERT INTO template(id,kind,settings) SELECT id,'document','{}' FROM e RETURNING id`, "catalog-"+uuid.NewString(), actor.UserID).Scan(&catalog); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `WITH e AS MATERIALIZED(SELECT create_entity_with_profile('document',$1,NULL,'Routing body',NULL,NULL,$2,'excalidraw') id) INSERT INTO document(id,doc_type,role) SELECT id,'excalidraw','standalone' FROM e RETURNING id`, catalog, actor.UserID).Scan(&body)
	}))
	for _, subject := range []uuid.UUID{actor.UserID, body} {
		for _, callerValue := range []string{``, `true`, `false`, `"forged"`, `null`} {
			original := `{"kept":"value"}`
			if callerValue != "" {
				original = `{"kept":"value","authoring":` + callerValue + `}`
			}
			raw := json.RawMessage(original)
			require.NoError(t, store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
				return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: "fixture.authoring.v1", AggregateID: subject, Payload: raw}})
			}))
			var stamped bool
			var kept string
			require.NoError(t, pool.QueryRow(ctx, `SELECT (payload->>'authoring')::boolean,payload->>'kept' FROM outbox WHERE kind='fixture.authoring.v1' AND aggregate_id=$1 ORDER BY id DESC LIMIT 1`, subject).Scan(&stamped, &kept))
			require.Equal(t, subject == body, stamped)
			require.Equal(t, "value", kept)
			require.JSONEq(t, original, string(raw), "stamping does not mutate the caller's bytes")
		}
	}
	stats := &app.SQLStats{}
	events := []kind.OutboxEvent{
		{Kind: "fixture.authoring.v1", AggregateID: actor.UserID, Payload: json.RawMessage(`{}`)},
		{Kind: "fixture.authoring.v1", AggregateID: body, Payload: json.RawMessage(`{}`)},
		{Kind: "fixture.authoring.v1", AggregateID: catalog, Payload: json.RawMessage(`{}`)},
	}
	require.NoError(t, store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		return tx.Enqueue(app.WithSQLStats(ctx, stats), events)
	}))
	queries, _ := stats.Snapshot()
	require.Equal(t, 2, queries, "one subject observation and one insert for the entire batch")
	require.NoError(t, store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error { return tx.Enqueue(ctx, nil) }))
	var before, after int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='fixture.authoring.v1'`).Scan(&before))
	err = store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		return tx.Enqueue(cancelled, []kind.OutboxEvent{{Kind: "fixture.authoring.v1", AggregateID: catalog, Payload: json.RawMessage(`{}`)}})
	})
	require.ErrorIs(t, err, context.Canceled, "an unavailable subject observation cannot produce an unstamped fact")
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='fixture.authoring.v1'`).Scan(&after))
	require.Equal(t, before, after)
}
