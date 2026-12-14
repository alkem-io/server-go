package nats_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	adapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

type receiptProbe struct {
	normal, inspected int
	inspect           func(context.Context, app.OutboxMessage) (bool, error)
}

func (p *receiptProbe) Handle(context.Context, app.OutboxMessage) error {
	p.normal++
	return nil
}

func (p *receiptProbe) AppliedReceipt(ctx context.Context, event app.OutboxMessage) (bool, error) {
	p.inspected++
	return p.inspect(ctx, event)
}

func receiptDelivery(ctx context.Context, t *testing.T, consumer *adapter.Consumer, durable jetstream.Consumer) {
	t.Helper()
	batch, err := durable.Fetch(1, jetstream.FetchMaxWait(time.Second))
	require.NoError(t, err)
	count := 0
	for msg := range batch.Messages() {
		count++
		require.NoError(t, consumer.Deliver(ctx, msg))
	}
	require.NoError(t, batch.Error())
	require.Equal(t, 1, count)
}

// This probe defends transport dispatch; the destination handler owns the exact
// document/version/fingerprint inspection proof.
func TestMissingSourceReceiptNeverExecutesTheCommand(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                         string
		policy                       kind.MissingSourcePolicy
		retained                     bool
		epoch                        int16
		applied                      bool
		inspectErr                   error
		deliveries                   int
		normal, inspections, letters int
		wireEpoch                    int16
	}{
		{"applied", kind.MissingSourceDestinationReceipt, false, 0, true, nil, 1, 0, 1, 0, 0},
		{"not_applied", kind.MissingSourceDestinationReceipt, false, 0, false, nil, 5, 0, 5, 1, 0},
		{"inspection_error", kind.MissingSourceDestinationReceipt, false, 0, false, errors.New("destination unavailable"), 5, 0, 5, 1, 0},
		{"default", "", false, 0, true, nil, 5, 0, 0, 1, 0},
		{"explicit_quarantine", kind.MissingSourceQuarantine, false, 0, true, nil, 5, 0, 0, 1, 0},
		{"retained", kind.MissingSourceDestinationReceipt, true, 0, true, nil, 1, 1, 0, 0, 0},
		{"retained_old_epoch", kind.MissingSourceDestinationReceipt, true, 1, true, nil, 1, 0, 0, 0, 0},
		{"retained_future_epoch", kind.MissingSourceDestinationReceipt, true, 0, true, nil, 5, 0, 0, 1, 1},
		{"audit_failure", kind.MissingSourceDestinationReceipt, false, 0, false, nil, 6, 0, 6, 1, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, pool, _, js := infrastructure(t)
			logs, observed := observer.New(zap.InfoLevel)
			client, err := adapter.Connect(ctx, config.IntegrationNATSURL(), zap.New(logs))
			require.NoError(t, err)
			defer func() { require.NoError(t, client.Close(ctx)) }()
			store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
			capability := "receipt-" + uuid.NewString()
			eventKind := "receipt.command." + uuid.NewString() + ".v1"
			mirror := testkit.DeclareOutbox(t, ctx, pool, capability, "command", false, eventKind)
			if test.policy != "" {
				_, err = pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,ARRAY['bindings',$2,'missing_source'],to_jsonb($3::text)) WHERE namespace||'.'||name=$1`, eventKind, capability, test.policy)
				require.NoError(t, err)
			}
			registry, err := postgres.LoadRegistry(ctx, pgscope.New(pool), mirror, consumers.Core(ctx, t, store))
			require.NoError(t, err)
			store.SetRegistry(registry)
			probe := &receiptProbe{}
			bindings := slices.DeleteFunc(slices.Clone(registry.Bindings), func(binding kind.Binding) bool { return binding.Capability != capability })
			consumer, err := client.Consumer(ctx, capability, bindings, probe, store, []time.Duration{time.Millisecond})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, js.DeleteConsumer(context.Background(), adapter.StreamName, capability)) })
			require.NoError(t, store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
				return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: eventKind, AggregateID: uuid.New(), Payload: []byte(`{}`)}})
			}))
			var event app.OutboxMessage
			require.NoError(t, pool.QueryRow(ctx, `SELECT id,kind,aggregate_id,payload,created_at,redelivery FROM outbox WHERE kind=$1`, eventKind).
				Scan(&event.ID, &event.Kind, &event.AggregateID, &event.Payload, &event.CreatedAt, &event.Redelivery))
			probe.inspect = func(_ context.Context, delivered app.OutboxMessage) (bool, error) {
				require.Equal(t, event.ID, delivered.ID, "receipt identity comes from the validated envelope")
				require.Equal(t, event.AggregateID, delivered.AggregateID)
				return test.applied, test.inspectErr
			}
			if test.retained {
				_, err = pool.Exec(ctx, `UPDATE outbox SET redelivery=$2 WHERE id=$1`, event.ID, test.epoch)
			} else {
				_, err = pool.Exec(ctx, `DELETE FROM outbox WHERE id=$1`, event.ID)
			}
			require.NoError(t, err)
			event.Redelivery = test.wireEpoch
			require.NoError(t, client.Publish(ctx, event))
			if test.name == "audit_failure" {
				_, err = pool.Exec(ctx, `CREATE FUNCTION refuse_receipt_dlq() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RAISE EXCEPTION 'audit unavailable'; END$$;
CREATE TRIGGER refuse_receipt_dlq BEFORE INSERT ON audit_entry FOR EACH ROW WHEN (NEW.action='dead_letter') EXECUTE FUNCTION refuse_receipt_dlq()`)
				require.NoError(t, err)
			}
			durable, err := js.Consumer(ctx, adapter.StreamName, capability)
			require.NoError(t, err)
			for attempt := range test.deliveries {
				receiptDelivery(ctx, t, consumer, durable)
				if test.name == "audit_failure" && attempt == 4 {
					info, err := durable.Info(ctx)
					require.NoError(t, err)
					require.EqualValues(t, 1, info.NumAckPending, "failed DLQ persistence must not ACK")
					_, err = pool.Exec(ctx, `DROP TRIGGER refuse_receipt_dlq ON audit_entry`)
					require.NoError(t, err)
				}
			}
			var letters int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE category='outbox' AND action='dead_letter' AND payload->>'capability'=$1`, capability).Scan(&letters))
			require.Equal(t, test.letters, letters)
			require.Equal(t, test.normal, probe.normal)
			require.Equal(t, test.inspections, probe.inspected)
			completed := observed.FilterMessage("command receipt applied").All()
			if test.name == "applied" {
				require.Len(t, completed, 1)
				require.Equal(t, event.ID, completed[0].ContextMap()["outboxID"])
				require.NotContains(t, completed[0].ContextMap(), "correlation", "the envelope has no correlation field")
				require.Equal(t, event.Kind, completed[0].ContextMap()["kind"])
				require.Equal(t, capability, completed[0].ContextMap()["capability"])
			} else {
				require.Empty(t, completed)
			}
			if test.inspectErr != nil {
				failures := observed.FilterMessage("command receipt check failed").All()
				require.Len(t, failures, test.inspections)
				require.Equal(t, event.ID, failures[0].ContextMap()["outboxID"])
				require.Equal(t, event.Kind, failures[0].ContextMap()["kind"])
				require.Equal(t, test.inspectErr.Error(), failures[0].ContextMap()["error"])
				var reason string
				require.NoError(t, pool.QueryRow(ctx, `SELECT payload->>'error' FROM audit_entry WHERE action='dead_letter' AND payload->>'capability'=$1`, capability).Scan(&reason))
				require.Contains(t, reason, test.inspectErr.Error())
			}
			info, err := durable.Info(ctx)
			require.NoError(t, err)
			require.Zero(t, info.NumAckPending)
		})
	}
}

func TestMissingSourceLookupFailureNeverInspectsAReceipt(t *testing.T) {
	t.Parallel()
	ctx, pool, client, js := infrastructure(t)
	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	capability := "receipt-read-failure-" + uuid.NewString()
	eventKind := "receipt.read-failure." + uuid.NewString() + ".v1"
	bindTestKinds(t, ctx, pool, store, capability, "command", eventKind)
	closed, err := pgxpool.NewWithConfig(ctx, pool.Config().Copy())
	require.NoError(t, err)
	closed.Close()
	probe := &receiptProbe{inspect: func(context.Context, app.OutboxMessage) (bool, error) { return true, nil }}
	consumer, err := client.Consumer(ctx, capability, []kind.Binding{{Kind: eventKind, Capability: capability, MissingSource: kind.MissingSourceDestinationReceipt}}, probe, postgres.NewStore(pgscope.New(closed), config.DefaultCorePolicy()), []time.Duration{time.Millisecond})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, js.DeleteConsumer(context.Background(), adapter.StreamName, capability)) })
	publishOne(t, ctx, store, pool, client, eventKind)
	durable, err := js.Consumer(ctx, adapter.StreamName, capability)
	require.NoError(t, err)
	for range 6 {
		receiptDelivery(ctx, t, consumer, durable)
	}
	info, err := durable.Info(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, info.NumAckPending)
	require.Zero(t, probe.normal)
	require.Zero(t, probe.inspected)
	var letters int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE action='dead_letter' AND payload->>'capability'=$1`, capability).Scan(&letters))
	require.Zero(t, letters)
}

func TestReceiptPolicyRequiresSupportedHandlerBeforeConsumerCreation(t *testing.T) {
	t.Parallel()
	ctx, _, client, js := infrastructure(t)
	for _, test := range []struct {
		policy  kind.MissingSourcePolicy
		handler app.ConsumerHandler
	}{
		{"", nil},
		{kind.MissingSourceDestinationReceipt, handlerFunc(func(context.Context, app.OutboxMessage) error { return nil })},
	} {
		capability := "refuse-receipt-" + uuid.NewString()
		_, err := client.Consumer(ctx, capability, []kind.Binding{{Kind: "fixture.receipt.v1", Capability: capability, MissingSource: test.policy}}, test.handler, failingReadAudit{}, []time.Duration{time.Millisecond})
		require.Error(t, err)
		_, err = js.Consumer(ctx, adapter.StreamName, capability)
		require.Error(t, err, "invalid wiring must refuse before creating a durable")
	}
}
