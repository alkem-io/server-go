package nats_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	adapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestConsumerCoalescesCurrentState(t *testing.T) {
	t.Parallel()
	for _, sample := range []struct {
		name        string
		facts, keys int
		optIn       bool
		wantCalls   int32
	}{
		{"bulk edit", 100, 1, true, 1},
		{"burst of a thousand in one window", 1000, 1, true, 1},
		{"two entities", 20, 2, true, 2},
		{"event history", 100, 1, false, 100},
	} {
		t.Run(sample.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			cells := make(chan uuid.UUID, sample.facts)
			observe := func(id uuid.UUID) {
				calls.Add(1)
				cells <- id
			}
			var handler app.ConsumerHandler = handlerFunc(func(_ context.Context, event app.OutboxMessage) error {
				observe(event.AggregateID)
				return nil
			})
			var options []adapter.ConsumerOptions
			if sample.optIn {
				handler, options = nil, []adapter.ConsumerOptions{aggregateWindow(func(_ context.Context, id uuid.UUID) error {
					observe(id)
					return nil
				})}
			}
			ctx, consumer, durable, _ := coalescingFixture(t, sample.facts, sample.keys, handler, options...)
			runConsumer(t, ctx, consumer)
			awaitDeliverySettled(t, ctx, durable)
			require.Equal(t, sample.wantCalls, calls.Load())
			seen := map[uuid.UUID]bool{}
			for range calls.Load() {
				seen[<-cells] = true
			}
			require.Len(t, seen, sample.keys)
			t.Logf("%d facts, %d distinct entities, %d handler calls", sample.facts, sample.keys, calls.Load())
		})
	}
	t.Run("subtree obligation", func(t *testing.T) {
		t.Parallel()
		var received atomic.Int32
		windows := make(chan []app.ReconcileTarget, 3)
		options := adapter.ConsumerOptions{Coalescing: &adapter.Coalescing{
			Window: 250 * time.Millisecond,
			Keys: func(event app.OutboxMessage) ([]app.ReconcileTarget, error) {
				return []app.ReconcileTarget{{ID: event.AggregateID, Subtree: received.Add(1) == 2}}, nil
			},
			Reconcile: func(_ context.Context, targets []app.ReconcileTarget) (map[uuid.UUID]error, error) {
				windows <- targets
				return nil, nil
			},
		}}
		ctx, consumer, durable, _ := coalescingFixture(t, 3, 1, nil, options)
		runConsumer(t, ctx, consumer)
		awaitDeliverySettled(t, ctx, durable)
		require.Len(t, windows, 1)
		targets := <-windows
		require.Len(t, targets, 1)
		require.True(t, targets[0].Subtree)
	})
}

func TestConsumerCoalescesLateArrival(t *testing.T) {
	// Serial: its publish must land within the last 100 ms of the window.
	var calls atomic.Int32
	options := aggregateWindow(func(context.Context, uuid.UUID) error {
		calls.Add(1)
		return nil
	})
	options.Coalescing.Window = 2 * time.Second
	ctx, consumer, durable, publish := coalescingFixture(t, 1, 1, nil, options)
	runConsumer(t, ctx, consumer)
	require.Eventually(t, func() bool {
		info, err := durable.Info(ctx)
		return err == nil && info.NumAckPending == 1 && info.NumWaiting == 1
	}, time.Second, time.Millisecond)

	// Publish after the first broker pull expires at 90% of the window.
	time.Sleep(19 * options.Coalescing.Window / 20)
	publish(1)
	awaitDeliverySettled(t, ctx, durable)
	require.EqualValues(t, 1, calls.Load(), "both deliveries share one window")
}

func TestCoalescedHandlerFailureRedeliversEveryFact(t *testing.T) {
	t.Parallel()
	const facts = 12
	var calls atomic.Int32
	retried, release := make(chan struct{}), make(chan struct{})
	project := func(ctx context.Context, _ uuid.UUID) error {
		if calls.Add(1) == 1 {
			return errors.New("projection unavailable")
		}
		close(retried)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}
	ctx, consumer, durable, _ := coalescingFixture(t, facts, 1, nil, aggregateWindow(project))
	runConsumer(t, ctx, consumer)
	select {
	case <-retried:
	case <-time.After(5 * time.Second):
		t.Fatal("the failed delivery group was not retried")
	}
	info, err := durable.Info(ctx)
	require.NoError(t, err)
	require.Zero(t, info.NumPending)
	require.Equal(t, facts, info.NumAckPending, "no original delivery was acknowledged")
	require.Equal(t, facts, info.NumRedelivered, "every original delivery was returned")
	close(release)
	awaitDeliverySettled(t, ctx, durable)
	require.EqualValues(t, 2, calls.Load())
}

func TestCoalescedFactWaitsForEveryTarget(t *testing.T) {
	t.Parallel()
	first, second := uuid.New(), uuid.New()
	var firstCalls, secondCalls atomic.Int32
	retried, release := make(chan struct{}), make(chan struct{})
	options := aggregateWindow(func(ctx context.Context, id uuid.UUID) error {
		switch id {
		case first:
			firstCalls.Add(1)
		case second:
			if secondCalls.Add(1) == 1 {
				return errors.New("secondary projection unavailable")
			}
			close(retried)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
			}
		}
		return nil
	})
	options.Coalescing.Keys = func(event app.OutboxMessage) ([]app.ReconcileTarget, error) {
		return []app.ReconcileTarget{{ID: event.AggregateID}, {ID: first}, {ID: second}, {ID: first}}, nil
	}
	ctx, consumer, durable, _ := coalescingFixture(t, 12, 2, nil, options)
	runConsumer(t, ctx, consumer)
	select {
	case <-retried:
	case <-time.After(5 * time.Second):
		t.Fatal("the failed secondary target was not retried")
	}
	info, err := durable.Info(ctx)
	require.NoError(t, err)
	require.Equal(t, 12, info.NumAckPending, "the primary target alone cannot acknowledge a fact")
	require.Equal(t, 12, info.NumRedelivered)
	close(release)
	awaitDeliverySettled(t, ctx, durable)
	require.EqualValues(t, 2, firstCalls.Load(), "shared and duplicated keys run once per attempt window")
	require.EqualValues(t, 2, secondCalls.Load())
}

func TestCoalescedBatchAcknowledgesDisjointSuccess(t *testing.T) {
	t.Parallel()
	options := aggregateWindow(nil)
	var failed uuid.UUID
	retried, release := make(chan []app.ReconcileTarget, 1), make(chan struct{})
	options.Coalescing.Reconcile = func(ctx context.Context, targets []app.ReconcileTarget) (map[uuid.UUID]error, error) {
		if failed == uuid.Nil {
			failed = targets[len(targets)-1].ID
			return map[uuid.UUID]error{failed: errors.New("one target unavailable")}, nil
		}
		retried <- targets
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return nil, nil
		}
	}
	ctx, consumer, durable, _ := coalescingFixture(t, 2, 2, nil, options)
	runConsumer(t, ctx, consumer)
	select {
	case targets := <-retried:
		require.Equal(t, []app.ReconcileTarget{{ID: failed}}, targets, "only the failed target is delivered again")
	case <-time.After(5 * time.Second):
		t.Fatal("the failed delivery was not retried")
	}
	info, err := durable.Info(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, info.NumAckPending)
	require.Equal(t, 1, info.NumRedelivered)
	close(release)
	awaitDeliverySettled(t, ctx, durable)
}

// A handler that runs twenty acknowledgement deadlines (the fixture's 50 ms backoff) is not handed to a second
// instance meanwhile, and its explicit retry still follows the backoff.
func TestConsumerHeartbeatKeepsALongHandlerToOneDelivery(t *testing.T) {
	t.Parallel()
	var attempts, running atomic.Int32
	var overlapped atomic.Bool
	handler := handlerFunc(func(ctx context.Context, _ app.OutboxMessage) error {
		if running.Add(1) > 1 {
			overlapped.Store(true)
		}
		defer running.Add(-1)
		if attempts.Add(1) > 1 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
		return errors.New("one retry")
	})
	ctx, consumer, durable, _ := coalescingFixture(t, 1, 1, handler, adapter.ConsumerOptions{Heartbeat: true})
	info, err := durable.Info(ctx)
	require.NoError(t, err)
	require.Equal(t, 50*time.Millisecond, info.Config.AckWait)
	runConsumer(t, ctx, consumer)
	runConsumer(t, ctx, consumer) // a second instance pulling from the same durable
	awaitDeliverySettled(t, ctx, durable)
	require.False(t, overlapped.Load(), "no second run starts while the long run is still working")
	require.EqualValues(t, 2, attempts.Load(), "one run per delivery: the long run, then its explicit retry")
}

// A coalesced run ends with the deliveries' acknowledgement deadline, the part of AckWait the window leaves: after it the
// broker delivers the facts again, and a run that is still writing would lay older content over what the next run wrote.
func TestCoalescedRunEndsWithTheDeliveriesAckDeadline(t *testing.T) {
	t.Parallel()
	options := aggregateWindow(nil)
	left := make(chan time.Duration, 1)
	options.Coalescing.Reconcile = func(ctx context.Context, _ []app.ReconcileTarget) (map[uuid.UUID]error, error) {
		deadline, bounded := ctx.Deadline()
		if !bounded {
			left <- -1
		} else {
			left <- time.Until(deadline)
		}
		return nil, nil
	}
	ctx, consumer, durable, _ := coalescingFixture(t, 1, 1, nil, options)
	info, err := durable.Info(ctx)
	require.NoError(t, err)
	require.Equal(t, options.Coalescing.Window+30*time.Second, info.Config.AckWait)
	runConsumer(t, context.WithoutCancel(ctx), consumer) // no deadline of its own: the bound under test is the only one
	select {
	case remaining := <-left:
		require.Positive(t, remaining, "the run's context has a deadline")
		require.Greater(t, remaining, 29*time.Second)
		require.LessOrEqual(t, remaining, 30*time.Second, "the window's share of AckWait is spent")
	case <-ctx.Done():
		t.Fatal("no run")
	}
}

func aggregateWindow(project func(context.Context, uuid.UUID) error) adapter.ConsumerOptions {
	return adapter.ConsumerOptions{Coalescing: &adapter.Coalescing{
		Window: 250 * time.Millisecond,
		Keys: func(event app.OutboxMessage) ([]app.ReconcileTarget, error) {
			return []app.ReconcileTarget{{ID: event.AggregateID}}, nil
		},
		Reconcile: func(ctx context.Context, targets []app.ReconcileTarget) (map[uuid.UUID]error, error) {
			failed := map[uuid.UUID]error{}
			for _, target := range targets {
				id := target.ID
				if err := project(ctx, id); err != nil {
					failed[id] = err
				}
			}
			return failed, nil
		},
	}}
}

func coalescingFixture(t *testing.T, facts, keys int, handler app.ConsumerHandler, options ...adapter.ConsumerOptions) (context.Context, *adapter.Consumer, jetstream.Consumer, func(int)) {
	t.Helper()
	ctx, pool, broker, js := infrastructure(t)
	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	capability := "coalescing-" + uuid.NewString()
	eventKind := "test." + capability + ".v1"
	class := "reconcile"
	if len(options) == 0 {
		class = "immutable_fact"
	}
	bindTestKinds(t, ctx, pool, store, capability, class, eventKind)
	consumer, err := broker.Consumer(ctx, capability, []kind.Binding{{Kind: eventKind, Capability: capability}},
		handler, store, []time.Duration{50 * time.Millisecond}, options...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, js.DeleteConsumer(ctx, adapter.StreamName, capability)) })
	ids := make([]uuid.UUID, keys)
	for i := range ids {
		ids[i] = uuid.New()
	}
	publish := func(count int) {
		t.Helper()
		events := make([]kind.OutboxEvent, count)
		for i := range events {
			events[i] = kind.OutboxEvent{Kind: eventKind, AggregateID: ids[i%keys], Payload: []byte(`{}`)}
		}
		require.NoError(t, store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
			return tx.Enqueue(ctx, events)
		}))
		published, err := store.PublishBatch(ctx, int32(count), broker.Publish) // #nosec G115 -- fixtures use at most 1,000 facts.
		require.NoError(t, err)
		require.Equal(t, count, published)
	}
	publish(facts)
	durable, err := js.Consumer(ctx, adapter.StreamName, capability)
	require.NoError(t, err)
	return ctx, consumer, durable, publish
}

func awaitDeliverySettled(t *testing.T, ctx context.Context, durable jetstream.Consumer) {
	t.Helper()
	require.Eventually(t, func() bool {
		info, err := durable.Info(ctx)
		return err == nil && info.NumPending == 0 && info.NumAckPending == 0
	}, 6*time.Second, 10*time.Millisecond)
}

func runConsumer(t *testing.T, ctx context.Context, consumer *adapter.Consumer) {
	t.Helper()
	ctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- consumer.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}
