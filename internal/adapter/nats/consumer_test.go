package nats_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	natsgo "github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	adapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/logging"
)

type handlerFunc func(context.Context, app.OutboxMessage) error

func (f handlerFunc) Handle(ctx context.Context, event app.OutboxMessage) error { return f(ctx, event) }

func TestMalformedEnvelopeQuarantine(t *testing.T) {
	t.Parallel()
	ctx, pool, client, js := infrastructure(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	aggregate := uuid.New()
	capability := "invalid-" + uuid.NewString()
	eventKind := "test.invalid." + uuid.NewString() + ".v1"
	var calls atomic.Int32
	consumer, err := client.Consumer(ctx, capability, []kind.Binding{{Kind: eventKind, Capability: capability}}, handlerFunc(func(context.Context, app.OutboxMessage) error { calls.Add(1); return nil }), store, []time.Duration{10 * time.Millisecond})
	require.NoError(t, err)
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- consumer.Run(runCtx) }()
	defer func() {
		stop()
		require.ErrorIs(t, <-done, context.Canceled)
	}()
	t.Cleanup(func() {
		require.NoError(t, js.DeleteConsumer(context.Background(), adapter.StreamName, capability))
		_, err := pool.Exec(context.Background(), "DELETE FROM audit_entry WHERE payload->>'capability'=$1", capability)
		require.NoError(t, err)
	})
	msg := natsgo.NewMsg("alkemio." + eventKind + "." + aggregate.String())
	msg.Data = []byte(`{"v":999,"outbox_id":"001","payload":{"secret":"do-not-copy"}}`)
	ack, err := js.PublishMsg(ctx, msg)
	require.NoError(t, err)
	auditID := uuid.NewSHA1(uuid.NameSpaceURL, []byte(fmt.Sprintf("alkemio/outbox/invalid/v1/%s/%d/%s", adapter.StreamName, ack.Sequence, capability)))
	require.Eventually(t, func() bool {
		var payload string
		err := pool.QueryRow(ctx, "SELECT payload::text FROM audit_entry WHERE id=$1", auditID).Scan(&payload)
		return err == nil && !strings.Contains(payload, "do-not-copy")
	}, 3*time.Second, 10*time.Millisecond)
	require.Zero(t, calls.Load())
}

func TestConsumerTransactionCommitsStateAndOutboxTogether(t *testing.T) {
	t.Parallel()
	ctx, pool, client, js := infrastructure(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	source := app.ActorFrom(ctx).Requester
	correlation := uuid.New()
	capability := "atomic-" + uuid.NewString()
	eventKind := "test.atomic." + uuid.NewString() + ".v1"
	bindTestKinds(t, ctx, pool, store, capability, "command", eventKind, "test.atomic-output.v1")
	var sourceID int64
	require.NoError(t, store.WithTx(logging.WithCorrelation(ctx, &correlation), func(ctx context.Context, tx app.Transaction) error {
		return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: eventKind, AggregateID: source, Payload: []byte(`{}`)}})
	}))
	var persisted *uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "SELECT id, correlation_id FROM outbox WHERE kind=$1", eventKind).Scan(&sourceID, &persisted))
	require.Equal(t, &correlation, persisted)
	type observation struct {
		id          uuid.UUID
		err         error
		source      int64
		correlation *uuid.UUID
	}
	rolledBack := make(chan observation, 1)
	committed := make(chan observation, 1)
	retry := make(chan struct{})
	forced := errors.New("forced after outbox insert")
	var calls atomic.Int32
	handler := handlerFunc(func(ctx context.Context, event app.OutboxMessage) error {
		first := calls.Add(1) == 1
		var id uuid.UUID
		err := store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
			id = uuid.New()
			// The audience type is gone; a plain spine node (no specialization, no profile) stands in.
			if err := tx.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by)
 VALUES($1,'licensing',platform_id(),'00000000-0000-0000-0000-00000000000b')`, id); err != nil {
				return err
			}
			node, err := tx.Entities().FindByID(ctx, id)
			if err != nil {
				return err
			}
			if node.ID != id {
				return errors.New("transaction read missed its uncommitted entity")
			}
			if err := tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: "test.atomic-output.v1", AggregateID: id, Payload: []byte(`{}`)}}); err != nil {
				return err
			}
			if first {
				return forced
			}
			return nil
		})
		result := observation{id: id, err: err, source: event.ID, correlation: logging.CorrelationID(ctx)}
		if first {
			rolledBack <- result
			select {
			case <-retry:
			case <-ctx.Done():
			}
			return err
		}
		if err == nil {
			committed <- result
		}
		return err
	})
	consumer, err := client.Consumer(ctx, capability, []kind.Binding{{Kind: eventKind, Capability: capability}}, handler, store, []time.Duration{100 * time.Millisecond})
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
	var failed observation
	select {
	case failed = <-rolledBack:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.ErrorIs(t, failed.err, forced)
	require.Equal(t, sourceID, failed.source)
	require.Equal(t, &correlation, failed.correlation)
	var n int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM entity WHERE id=$1", failed.id).Scan(&n))
	require.Zero(t, n)
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM outbox WHERE aggregate_id=$1", failed.id).Scan(&n))
	require.Zero(t, n)
	close(retry)
	var delivered observation
	select {
	case delivered = <-committed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	saved := delivered.id
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DELETE FROM outbox WHERE aggregate_id=ANY($1::uuid[])", []uuid.UUID{source, saved})
		require.NoError(t, err)
		require.NoError(t, js.DeleteConsumer(context.Background(), adapter.StreamName, capability))
	})
	require.Equal(t, sourceID, delivered.source)
	require.Equal(t, &correlation, delivered.correlation)
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM entity WHERE id=$1", saved).Scan(&n))
	require.Equal(t, 1, n)
	require.NoError(t, pool.QueryRow(ctx, "SELECT correlation_id FROM outbox WHERE aggregate_id=$1 AND kind='test.atomic-output.v1'", saved).Scan(&persisted))
	require.Equal(t, &correlation, persisted)
}

func TestDocumentDeletionConsumerRestoresOnlyPresentCorrelation(t *testing.T) {
	t.Parallel()
	ctx, _, client, _ := infrastructure(t)
	type observed struct {
		document    uuid.UUID
		correlation *uuid.UUID
	}
	delivered := make(chan observed, 3)
	documents := [2]uuid.UUID{uuid.New(), uuid.New()}
	var failedOnce atomic.Bool
	stop, err := client.ConsumeKind(ctx, "document.deleted.v1", "", func(ctx context.Context, event adapter.Envelope) error {
		document := event.AggregateID
		if document == documents[0] || document == documents[1] {
			delivered <- observed{document, logging.CorrelationID(ctx)}
		}
		if document == documents[0] && !failedOnce.Swap(true) {
			return errors.New("room close failed on first delivery")
		}
		return nil
	})
	require.NoError(t, err)
	defer stop()
	trace := uuid.New()
	for index, correlation := range []*uuid.UUID{&trace, nil} {
		document := documents[index]
		require.NoError(t, client.Publish(ctx, app.OutboxMessage{ID: time.Now().UnixNano() + int64(index), Kind: "document.deleted.v1",
			AggregateID: document, CorrelationID: correlation, Payload: []byte(`{}`), CreatedAt: time.Now()}))
		attempts := 1
		if correlation != nil {
			attempts = 2
		}
		for range attempts {
			select {
			case got := <-delivered:
				require.Equal(t, document, got.document)
				require.Equal(t, correlation, got.correlation)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
}
func TestKindConsumerResumesAfterItsConsumerIsDeleted(t *testing.T) {
	ctx, _, client, js := infrastructure(t)
	eventKind := "test.resume." + uuid.NewString() + ".v1"
	retried, missed := uuid.New(), uuid.New()
	failed := make(chan struct{})
	var failures atomic.Int32
	delivered := make(chan uuid.UUID, 4)
	stop, err := client.ConsumeKind(ctx, eventKind, "", func(_ context.Context, event adapter.Envelope) error {
		aggregate := event.AggregateID
		if aggregate == retried && failures.Add(1) == 1 {
			close(failed)
			return errors.New("first delivery fails")
		}
		delivered <- aggregate
		return nil
	})
	require.NoError(t, err)
	t.Cleanup(stop)
	publish := func(aggregate uuid.UUID) {
		require.NoError(t, client.Publish(ctx, app.OutboxMessage{ID: time.Now().UnixNano(), Kind: eventKind,
			AggregateID: aggregate, Payload: []byte(`{}`), CreatedAt: time.Now()}))
	}
	publish(retried)
	select {
	case <-failed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stream, err := js.Stream(ctx, adapter.StreamName)
	require.NoError(t, err)
	consumers := stream.ListConsumers(ctx)
	deleted := 0
	for info := range consumers.Info() {
		if info.Config.FilterSubject == "alkemio."+eventKind+".*" {
			require.NoError(t, js.DeleteConsumer(ctx, adapter.StreamName, info.Name))
			deleted++
		}
	}
	require.NoError(t, consumers.Err())
	require.Equal(t, 1, deleted)
	publish(missed)
	got := map[uuid.UUID]bool{}
	for len(got) < 2 {
		select {
		case id := <-delivered:
			got[id] = true
		case <-ctx.Done():
			t.Fatalf("delivered %v, want the retried and the missed fact: %v", got, ctx.Err())
		}
	}
	require.True(t, got[retried] && got[missed], "delivered %v", got)
}

func TestAccessChangeDeliveryUsesConsumerDeadline(t *testing.T) {
	ctx, _, client, _ := infrastructure(t)
	deadline, ok := ctx.Deadline()
	require.True(t, ok)
	document := uuid.New()
	received := make(chan time.Time, 1)
	stop, err := client.ConsumeKind(ctx, adapter.AccessChangedKind, "", func(ctx context.Context, event adapter.Envelope) error {
		if event.AggregateID == document {
			deadline, _ := ctx.Deadline()
			received <- deadline
		}
		return nil
	})
	require.NoError(t, err)
	defer stop()
	require.NoError(t, client.Publish(ctx, app.OutboxMessage{ID: time.Now().UnixNano(), Kind: adapter.AccessChangedKind,
		AggregateID: document, Payload: []byte(`{"scope":"subtree"}`), CreatedAt: time.Now()}))
	select {
	case got := <-received:
		require.Equal(t, deadline, got)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestMalformedAccessChangeTerminatesDelivery(t *testing.T) {
	ctx, _, client, js := infrastructure(t)
	durable := "access-scope-" + uuid.NewString()
	kind := "test." + durable + ".v1"
	nc, err := natsgo.Connect(deploymentconfig.IntegrationNATSURL())
	require.NoError(t, err)
	defer nc.Close()
	terminal, err := nc.SubscribeSync("$JS.EVENT.ADVISORY.CONSUMER.MSG_TERMINATED." + adapter.StreamName + "." + durable)
	require.NoError(t, err)
	require.NoError(t, nc.FlushWithContext(ctx))

	stop, err := client.ConsumeKind(ctx, kind, durable, func(_ context.Context, event adapter.Envelope) error {
		_, err := event.AccessScope()
		return err
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		stop()
		require.NoError(t, js.DeleteConsumer(ctx, adapter.StreamName, durable))
	})
	require.NoError(t, client.Publish(ctx, app.OutboxMessage{ID: time.Now().UnixNano(), Kind: kind,
		AggregateID: uuid.New(), Payload: []byte(`{"scope":"space"}`), CreatedAt: time.Now()}))
	_, err = terminal.NextMsgWithContext(ctx)
	require.NoError(t, err)
}

// A fact that keeps failing is delivered again for as long as it fails, a little more slowly each time: the first retry
// comes after a second, the next after two.
func TestKindConsumerRetriesAFailingFactMoreSlowlyEachTime(t *testing.T) {
	ctx, _, client, _ := infrastructure(t)
	eventKind := "test.backoff." + uuid.NewString() + ".v1"
	aggregate := uuid.New()
	times := make(chan time.Time, 4)
	stop, err := client.ConsumeKind(ctx, eventKind, "", func(_ context.Context, event adapter.Envelope) error {
		if event.AggregateID != aggregate {
			return nil
		}
		times <- time.Now()
		return errors.New("the service it needs is down")
	})
	require.NoError(t, err)
	t.Cleanup(stop)
	require.NoError(t, client.Publish(ctx, app.OutboxMessage{ID: time.Now().UnixNano(), Kind: eventKind,
		AggregateID: aggregate, Payload: []byte(`{}`), CreatedAt: time.Now()}))
	var seen []time.Time
	for len(seen) < 3 {
		select {
		case at := <-times:
			seen = append(seen, at)
		case <-ctx.Done():
			t.Fatalf("delivered %d times: %v", len(seen), ctx.Err())
		}
	}
	require.GreaterOrEqual(t, seen[1].Sub(seen[0]), time.Second)
	require.GreaterOrEqual(t, seen[2].Sub(seen[1]), 2*time.Second, "the second retry waits longer than the first")
}

// A handler that asks a service that never answers is ended at the consumer's acknowledgement deadline, not held until the
// service stops: the fact is then delivered again and handled, and the facts behind it are not stuck (live access checks
// ask Core, which may accept a batch and stay silent).
func TestKindConsumerEndsAHandlerAtItsAcknowledgementDeadline(t *testing.T) {
	ctx, _, client, js := infrastructure(t)
	durable := "silent-core-" + uuid.NewString()
	eventKind := "test." + durable + ".v1"
	stop, err := client.ConsumeKind(ctx, eventKind, durable, func(context.Context, adapter.Envelope) error { return nil })
	require.NoError(t, err)
	stop()
	t.Cleanup(func() { require.NoError(t, js.DeleteConsumer(context.Background(), adapter.StreamName, durable)) })
	consumer, err := js.Consumer(ctx, adapter.StreamName, durable)
	require.NoError(t, err)
	config := consumer.CachedInfo().Config
	config.AckWait = time.Second
	_, err = js.UpdateConsumer(ctx, adapter.StreamName, config)
	require.NoError(t, err)

	var deliveries atomic.Int32
	ended, again := make(chan time.Duration, 1), make(chan struct{}, 1)
	aggregate := uuid.New()
	stop, err = client.ConsumeKind(ctx, eventKind, durable, func(ctx context.Context, event adapter.Envelope) error {
		if event.AggregateID != aggregate {
			return nil
		}
		if deliveries.Add(1) > 1 {
			again <- struct{}{}
			return nil
		}
		started := time.Now()
		<-ctx.Done() // the silent service
		ended <- time.Since(started)
		return ctx.Err()
	})
	require.NoError(t, err)
	t.Cleanup(stop)
	require.NoError(t, client.Publish(ctx, app.OutboxMessage{ID: time.Now().UnixNano(), Kind: eventKind,
		AggregateID: aggregate, Payload: []byte(`{}`), CreatedAt: time.Now()}))
	select {
	case held := <-ended:
		require.LessOrEqual(t, held, 2*time.Second, "the silent handler ended at the consumer's 1 s acknowledgement deadline")
	case <-ctx.Done():
		t.Fatal("the handler was held until the service stopped")
	}
	select {
	case <-again:
	case <-ctx.Done():
		t.Fatal("the fact was not delivered again after its handler was ended")
	}
}
