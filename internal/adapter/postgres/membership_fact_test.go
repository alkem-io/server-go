package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestMembershipFactDeclarationsAndRollback(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	registry, err := LoadRegistry(ctx, pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(ctx, t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.NoError(t, err)
	require.Contains(t, registry.Bindings, kind.Binding{
		Kind: "member.joined.v1", Capability: "activity", Owner: "core", Handler: app.ActivityHandlerName,
	})
	var actor uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Fact','Actor','Fact Actor')->>'user_id')::uuid`, uuid.NewString()+"@example.test").Scan(&actor))
	for _, name := range []string{"membership.requested.v1", "member.joined.v1"} {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, registry.ProducerKinds, name)
			var replay bool
			require.NoError(t, pool.QueryRow(ctx, `SELECT (options#>>'{replay,enabled}')::boolean FROM attribute_type WHERE namespace||'.'||name=$1 AND kind='outbox'`, name).Scan(&replay))
			require.False(t, replay)
			body := map[string]any{
				"resource_id": actor, "occurred_at": "2026-10-20T00:00:00Z", "roles": []string{"member"},
				"attribution": map[string]any{"effective": actor, "member": actor},
				"refs":        map[string]any{"actors": []uuid.UUID{actor}, "subjects": []uuid.UUID{actor}},
				"actor_facts": map[uuid.UUID]any{actor: map[string]any{"display_name": "Fact Actor", "handle": nil, "actor_type": "user"}},
			}
			if name == "membership.requested.v1" {
				body["attribution"] = map[string]any{"effective": actor, "requester": actor}
				body["request_id"] = uuid.New()
				body["direction"] = "inbound"
				body["language"] = nil
			} else {
				body["origin"] = "direct"
			}
			payload, err := json.Marshal(body)
			require.NoError(t, err)
			tx, err := pool.Begin(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
			writeCtx := app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
			require.NoError(t, bindFixtureWriter(writeCtx, tx, actor))
			var id int64
			require.NoError(t, tx.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload) VALUES($1,$2,$3) RETURNING id`, name, actor, payload).Scan(&id))
			_, err = tx.Exec(ctx, `UPDATE profile SET display_name='Changed after event' WHERE entity_id=$1`, actor)
			require.NoError(t, err)
			var frozen string
			require.NoError(t, tx.QueryRow(ctx, `SELECT payload#>>ARRAY['actor_facts',($2::uuid)::text,'display_name'] FROM outbox WHERE id=$1`, id, actor).Scan(&frozen))
			require.Equal(t, "Fact Actor", frozen)
			require.NoError(t, tx.Rollback(ctx))
			var rows int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE id=$1`, id).Scan(&rows))
			require.Zero(t, rows, "fact rolls back with state")
		})
	}
}
