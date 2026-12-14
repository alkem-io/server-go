package postgres

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestEnqueueRejectsUnboundKind(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)

	s := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	registry, err := LoadRegistry(context.Background(), pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(context.Background(), t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.NoError(t, err)
	s.SetRegistry(registry)

	ctx := provisioningFixtureContext(t, s)
	aggID := uuid.New() // unique sentinel — lets the assertion scope to this attempt only
	var enqueueErr error
	_ = s.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		enqueueErr = tx.Enqueue(ctx, []kind.OutboxEvent{
			{Kind: "fixture.undeclared.v1", AggregateID: aggID, Payload: []byte(`{"v":1}`)},
		})
		return enqueueErr // roll back: the row must not exist
	})

	require.ErrorIs(t, enqueueErr, domain.ErrKindUnbound)
	require.ErrorContains(t, enqueueErr, "fixture.undeclared.v1")

	// Confirm no row was written for this specific attempt.
	var count int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM outbox WHERE aggregate_id = $1`, aggID).Scan(&count))
	assert.Zero(t, count, "no outbox row must be written when Enqueue returns ErrKindUnbound")
}

func TestProducerAdmissionIsIndependentOfConsumerBindings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := testkit.RegistryDatabase(t)
	mirror := testkit.DeclareOutbox(t, ctx, pool, "fixture", "immutable_fact", false, "fixture.producer.v1")
	_, err := pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{bindings}','{}') WHERE namespace='fixture' AND name='producer.v1'`)
	require.NoError(t, err)
	registry, err := LoadRegistry(ctx, pgscope.New(pool), mirror, consumers.Core(ctx, t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.NoError(t, err)
	require.Contains(t, registry.ProducerKinds, "fixture.producer.v1")
	require.NotContains(t, registry.ProducerKinds, "fixture.unknown.v1")
	require.False(t, slices.ContainsFunc(registry.Bindings, func(binding kind.Binding) bool {
		return binding.Kind == "fixture.producer.v1"
	}))
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	store.SetRegistry(registry)
	ctx = provisioningFixtureContext(t, store)
	aggregate := uuid.New()
	event := kind.OutboxEvent{Kind: "fixture.producer.v1", AggregateID: aggregate, Payload: []byte(`{}`)}
	require.NoError(t, store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error { return tx.Enqueue(ctx, []kind.OutboxEvent{event}) }))
	var count int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND published_at IS NULL", aggregate).Scan(&count))
	require.Equal(t, 1, count, "a producer without consumers must retain its source row")
	rollbackID := uuid.New()
	event.AggregateID = rollbackID
	err = store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		return tx.Enqueue(ctx, []kind.OutboxEvent{event, {Kind: "fixture.unknown.v1", AggregateID: rollbackID, Payload: []byte(`{}`)}})
	})
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	require.ErrorContains(t, err, "fixture.unknown.v1")
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM outbox WHERE aggregate_id=$1", rollbackID).Scan(&count))
	require.Zero(t, count, "a later admission failure rolls back preceding outbox writes")
}
