package nats_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	adapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
)

type failingReadAudit struct{ err error }

func (f failingReadAudit) CurrentOutboxAttempts(context.Context, []int64) (map[int64]int16, error) {
	return nil, f.err
}

func (f failingReadAudit) DeadLetter(context.Context, app.DeadLetter) error { return nil }

func publishOne(t *testing.T, ctx context.Context, store *postgres.Store, pool *pgxpool.Pool, client *adapter.Client, eventKind string) {
	t.Helper()
	require.NoError(t, store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: eventKind, AggregateID: uuid.New(), Payload: []byte(`{}`)}})
	}))
	publishFixtureEvent(t, ctx, pool, client, eventKind)
}

// An unreadable attempt counter must redeliver with backoff and never invoke
// the handler: the projection cannot decide supersession from a failed read.
func TestConsumerAuditReadFailureNaksWithoutInvokingHandler(t *testing.T) {
	t.Parallel()
	ctx, pool, client, js := infrastructure(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	capability := "read-failure-" + uuid.NewString()
	eventKind := "audit.read-failure." + uuid.NewString() + ".v1"
	bindTestKinds(t, ctx, pool, store, capability, "immutable_fact", eventKind)
	t.Cleanup(func() {
		require.NoError(t, js.DeleteConsumer(context.Background(), adapter.StreamName, capability))
	})
	var calls atomic.Int32
	consumer, err := client.Consumer(ctx, capability, []kind.Binding{{Kind: eventKind, Capability: capability}},
		handlerFunc(func(context.Context, app.OutboxMessage) error { calls.Add(1); return nil }),
		failingReadAudit{err: errors.New("audit read failed")}, []time.Duration{10 * time.Millisecond})
	require.NoError(t, err)
	publishOne(t, ctx, store, pool, client, eventKind)
	durable, err := js.Consumer(ctx, adapter.StreamName, capability)
	require.NoError(t, err)
	batch, err := durable.Fetch(1, jetstream.FetchMaxWait(2*time.Second))
	require.NoError(t, err)
	delivered := 0
	for msg := range batch.Messages() {
		delivered++
		require.NoError(t, consumer.Deliver(ctx, msg))
	}
	require.NoError(t, batch.Error())
	require.Equal(t, 1, delivered)
	require.Zero(t, calls.Load(), "handler ran on a failed attempt read")
	require.Eventually(t, func() bool {
		again, err := durable.Fetch(1, jetstream.FetchMaxWait(time.Second))
		if err != nil {
			return false
		}
		defer func() { _ = again.Error() }()
		for msg := range again.Messages() {
			metadata, err := msg.Metadata()
			return err == nil && metadata.NumDelivered >= 2
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)
}

// A delivery that fails after the handler (here the ack, because the run was
// stopped mid-delivery) is returned by Run, never swallowed into another fetch.
func TestConsumerRunSurfacesDeliveryFailure(t *testing.T) {
	t.Parallel()
	ctx, pool, client, js := infrastructure(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	capability := "delivery-failure-" + uuid.NewString()
	eventKind := "audit.delivery-failure." + uuid.NewString() + ".v1"
	bindTestKinds(t, ctx, pool, store, capability, "immutable_fact", eventKind)
	t.Cleanup(func() {
		require.NoError(t, js.DeleteConsumer(context.Background(), adapter.StreamName, capability))
	})
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	consumer, err := client.Consumer(ctx, capability, []kind.Binding{{Kind: eventKind, Capability: capability}},
		handlerFunc(func(context.Context, app.OutboxMessage) error { stop(); return nil }),
		store, []time.Duration{10 * time.Millisecond})
	require.NoError(t, err)
	publishOne(t, ctx, store, pool, client, eventKind)
	err = consumer.Run(runCtx)
	require.ErrorIs(t, err, context.Canceled)
}

func publishFixtureEvent(t *testing.T, ctx context.Context, pool *pgxpool.Pool, client *adapter.Client, eventKind string) {
	t.Helper()
	var event app.OutboxMessage
	require.NoError(t, pool.QueryRow(ctx, `SELECT id,kind,aggregate_id,payload,created_at,redelivery
 FROM outbox WHERE kind=$1 ORDER BY id DESC LIMIT 1`, eventKind).Scan(
		&event.ID, &event.Kind, &event.AggregateID, &event.Payload, &event.CreatedAt, &event.Redelivery))
	require.NoError(t, client.Publish(ctx, event))
}
