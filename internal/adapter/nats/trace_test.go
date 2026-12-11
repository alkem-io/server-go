package nats_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	adapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
)

// The consumer span of an event continues the trace of the span that enqueued it, through the outbox row and the
// JetStream header.
func TestConsumerContinuesTheEnqueuingTrace(t *testing.T) {
	spans, provider := recordSpans(t)
	ctx, pool, client, js := infrastructure(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	source := app.ActorFrom(ctx).Requester
	capability := "traced-" + uuid.NewString()
	eventKind := "test.traced." + uuid.NewString() + ".v1"
	bindTestKinds(t, ctx, pool, store, capability, "command", eventKind)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DELETE FROM outbox WHERE kind=$1", eventKind)
		require.NoError(t, err)
		require.NoError(t, js.DeleteConsumer(context.Background(), adapter.StreamName, capability))
	})

	requestCtx, request := provider.Tracer("test").Start(ctx, "request")
	require.NoError(t, store.WithTx(requestCtx, func(ctx context.Context, tx app.Transaction) error {
		return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: eventKind, AggregateID: source, Payload: []byte(`{}`)}})
	}))
	request.End()
	var persisted *string
	require.NoError(t, pool.QueryRow(ctx, "SELECT trace_parent FROM outbox WHERE kind=$1", eventKind).Scan(&persisted))
	require.NotNil(t, persisted)
	require.Contains(t, *persisted, request.SpanContext().TraceID().String())

	handled := make(chan trace.SpanContext, 1)
	consumer, err := client.Consumer(ctx, capability, []kind.Binding{{Kind: eventKind, Capability: capability}},
		handlerFunc(func(ctx context.Context, _ app.OutboxMessage) error {
			handled <- trace.SpanContextFromContext(ctx)
			return nil
		}), store, []time.Duration{100 * time.Millisecond})
	require.NoError(t, err)
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- consumer.Run(runCtx) }()
	defer func() {
		stop()
		require.ErrorIs(t, <-done, context.Canceled)
	}()
	count, err := store.PublishBatch(ctx, 100, client.Publish)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	select {
	case got := <-handled:
		require.Equal(t, request.SpanContext().TraceID(), got.TraceID())
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Eventually(t, func() bool {
		for _, span := range spans.Ended() {
			if span.Name() == "consume "+capability {
				return span.Parent().SpanID() == request.SpanContext().SpanID()
			}
		}
		return false
	}, 5*time.Second, 50*time.Millisecond)
}

// A delivery whose source row is gone is sanitized before quarantine; its consumer span still continues the trace that
// enqueued it.
func TestMissingSourceDeliveryContinuesTheEnqueuingTrace(t *testing.T) {
	spans, provider := recordSpans(t)
	ctx, pool, client, js := infrastructure(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	capability := "traced-missing-" + uuid.NewString()
	eventKind := "test.traced-missing." + uuid.NewString() + ".v1"
	bindTestKinds(t, ctx, pool, store, capability, "command", eventKind)
	t.Cleanup(func() {
		require.NoError(t, js.DeleteConsumer(context.Background(), adapter.StreamName, capability))
	})
	var handled atomic.Int32
	consumer, err := client.Consumer(ctx, capability, []kind.Binding{{Kind: eventKind, Capability: capability}},
		handlerFunc(func(context.Context, app.OutboxMessage) error { handled.Add(1); return nil }), store, []time.Duration{time.Millisecond})
	require.NoError(t, err)

	requestCtx, request := provider.Tracer("test").Start(ctx, "request")
	require.NoError(t, store.WithTx(requestCtx, func(ctx context.Context, tx app.Transaction) error {
		return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: eventKind, AggregateID: app.ActorFrom(ctx).Requester, Payload: []byte(`{}`)}})
	}))
	request.End()
	count, err := store.PublishBatch(ctx, 100, client.Publish)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	_, err = pool.Exec(ctx, "DELETE FROM outbox WHERE kind=$1", eventKind)
	require.NoError(t, err)

	durable, err := js.Consumer(ctx, adapter.StreamName, capability)
	require.NoError(t, err)
	receiptDelivery(ctx, t, consumer, durable)
	require.Zero(t, handled.Load(), "a missing source never reaches the handler")
	var consumed []sdktrace.ReadOnlySpan
	for _, span := range spans.Ended() {
		if span.Name() == "consume "+capability {
			consumed = append(consumed, span)
		}
	}
	require.Len(t, consumed, 1)
	require.Equal(t, request.SpanContext().SpanID(), consumed[0].Parent().SpanID())
	require.Equal(t, request.SpanContext().TraceID(), consumed[0].SpanContext().TraceID())
}

// A coalesced batch is reconciled once; the reconciliation span links to the trace of every event it covers.
func TestCoalescedReconciliationLinksEveryProducerTrace(t *testing.T) {
	spans, provider := recordSpans(t)
	ctx, pool, client, js := infrastructure(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	capability := "traced-coalesced-" + uuid.NewString()
	eventKind := "test.traced-coalesced." + uuid.NewString() + ".v1"
	bindTestKinds(t, ctx, pool, store, capability, "reconcile", eventKind)
	t.Cleanup(func() {
		require.NoError(t, js.DeleteConsumer(context.Background(), adapter.StreamName, capability))
	})

	producers := make([]trace.SpanContext, 2)
	for i := range producers {
		requestCtx, request := provider.Tracer("test").Start(ctx, "request")
		require.NoError(t, store.WithTx(requestCtx, func(ctx context.Context, tx app.Transaction) error {
			return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: eventKind, AggregateID: uuid.New(), Payload: []byte(`{}`)}})
		}))
		request.End()
		producers[i] = request.SpanContext()
	}
	require.NotEqual(t, producers[0].TraceID(), producers[1].TraceID())
	count, err := store.PublishBatch(ctx, 100, client.Publish)
	require.NoError(t, err)
	require.Equal(t, 2, count)

	type run struct {
		span    trace.SpanContext
		targets int
	}
	runs := make(chan run, 2)
	consumer, err := client.Consumer(ctx, capability, []kind.Binding{{Kind: eventKind, Capability: capability}}, nil, store,
		[]time.Duration{50 * time.Millisecond}, adapter.ConsumerOptions{Coalescing: &adapter.Coalescing{
			Window: 250 * time.Millisecond,
			Keys: func(event app.OutboxMessage) ([]app.ReconcileTarget, error) {
				return []app.ReconcileTarget{{ID: event.AggregateID}}, nil
			},
			Reconcile: func(ctx context.Context, targets []app.ReconcileTarget) (map[uuid.UUID]error, error) {
				runs <- run{trace.SpanContextFromContext(ctx), len(targets)}
				return nil, nil
			},
		}})
	require.NoError(t, err)
	runConsumer(t, ctx, consumer)
	durable, err := js.Consumer(ctx, adapter.StreamName, capability)
	require.NoError(t, err)
	awaitDeliverySettled(t, ctx, durable)

	require.Len(t, runs, 1, "both events share one reconciliation")
	reconciled := <-runs
	require.Equal(t, 2, reconciled.targets)
	var reconciliation sdktrace.ReadOnlySpan
	for _, span := range spans.Ended() {
		if span.SpanContext().SpanID() == reconciled.span.SpanID() {
			reconciliation = span
		}
	}
	require.NotNil(t, reconciliation)
	require.Equal(t, "consume "+capability, reconciliation.Name())
	linked := make([]trace.SpanContext, 0, len(reconciliation.Links()))
	for _, link := range reconciliation.Links() {
		linked = append(linked, link.SpanContext.WithRemote(false))
	}
	require.ElementsMatch(t, producers, linked)
}

func recordSpans(t *testing.T) (*tracetest.SpanRecorder, *sdktrace.TracerProvider) {
	t.Helper()
	spans := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans), sdktrace.WithSampler(sdktrace.AlwaysSample()))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetTracerProvider(previous)
	})
	return spans, provider
}
