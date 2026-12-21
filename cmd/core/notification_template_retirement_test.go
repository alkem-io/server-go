package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestTemplateRetirementNoticeOverHTTP(t *testing.T) {
	// Serial: starts its own service containers.
	f := newDocumentFixture(t)
	const factKind, purpose = "template.defaults_cleared.v1", "template_defaults_cleared"
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
VALUES ($1,$2,'admin'),($3,platform_id(),'content-full-access'),
       ($4,platform_id(),'operations-admin') ON CONFLICT DO NOTHING`, f.admin, f.space, f.member, f.outsider)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
SELECT $1,id,false,false,false FROM attribute_type WHERE kind='notification' AND namespace='core' AND name=$2`, f.admin, purpose)
	require.NoError(t, err)

	template, stage := uuid.New(), uuid.New()
	for _, fixture := range []struct {
		scope  uuid.UUID
		slots  []string
		stages []uuid.UUID
	}{
		{f.space, []string{"subspace_default"}, []uuid.UUID{stage}},
		{entity.PlatformID, []string{"subspace"}, []uuid.UUID{}},
	} {
		payload, err := json.Marshal(map[string]any{
			"template_id": template, "cleared_slots": fixture.slots, "cleared_stage_ids": fixture.stages,
			"refs": map[string][]uuid.UUID{"actors": {f.admin}, "subjects": {fixture.scope, template}}, "attribution": map[string]uuid.UUID{"effective": f.admin},
		})
		require.NoError(t, err)
		require.NoError(t, f.store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
			return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: factKind, AggregateID: fixture.scope, Payload: payload}})
		}))
	}
	outbox := f.services.outbox
	outbox.bindings = nil
	for _, binding := range f.services.outbox.bindings {
		if binding.Kind == factKind {
			outbox.bindings = append(outbox.bindings, binding)
		}
	}
	require.Len(t, outbox.bindings, 1)
	outbox.backoff = []time.Duration{time.Second}
	require.NoError(t, serveWithOutbox(ctx, f.store, outbox, testBroker(t, runtimeStartupNATS(t)), zap.NewNop(), func(ctx context.Context) error {
		require.Eventually(t, func() bool {
			var complete int
			err := f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind=$1 AND notification_intake_complete`, factKind).Scan(&complete)
			return err == nil && complete == 2
		}, 8*time.Second, 25*time.Millisecond)
		const query = `{ notifications { edges { node { type category payload } } } }`
		inbox := func(actor uuid.UUID) string {
			t.Helper()
			var data json.RawMessage
			require.Empty(t, f.call(t, actor, query, nil, &data))
			return string(data)
		}
		space := inbox(f.admin)
		require.Contains(t, space, "Template defaults cleared")
		require.Contains(t, space, "subspace_default")
		require.Contains(t, space, stage.String())
		require.NotContains(t, space, template.String())
		platform := inbox(f.member)
		require.Contains(t, platform, "Template defaults cleared")
		require.Contains(t, platform, `"cleared_slots":["subspace"]`)
		require.NotContains(t, platform, "subspace_default")
		require.JSONEq(t, `{"notifications":{"edges":[]}}`, inbox(f.outsider))
		var delivery int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE purpose=$1`, purpose).Scan(&delivery))
		require.Zero(t, delivery)
		return nil
	}))
}
