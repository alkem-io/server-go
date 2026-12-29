package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/search"
	"github.com/alkem-io/server-go/internal/testkit"
)

type testRelayStore func(context.Context, int32, func(context.Context, app.OutboxMessage) error) (int, error)

func (f testRelayStore) PublishBatch(ctx context.Context, limit int32, publish func(context.Context, app.OutboxMessage) error) (int, error) {
	return f(ctx, limit, publish)
}

func TestCoreOutboxRegistrationRecoversAfterTwentySeconds(t *testing.T) {
	// Serial: uses the shard's NATS, whose stream and consumer names are fixed.
	synctest.Test(t, func(t *testing.T) {
		logCore, logs := observer.New(zap.WarnLevel)
		consumer := &natsadapter.Consumer{}
		start := time.Now()
		got, err := retryBrokerStartup(t.Context(), "register consumer notifications", zap.New(logCore), func(attempt context.Context) (*natsadapter.Consumer, error) {
			_, bounded := attempt.Deadline()
			require.False(t, bounded, "an attempt runs under the caller's context, with no deadline of its own")
			if time.Since(start) < 20*time.Second {
				return nil, errors.Join(natsgo.ErrDisconnected, errors.New("private broker detail"))
			}
			return consumer, nil
		})
		require.NoError(t, err)
		require.Same(t, consumer, got)
		require.Equal(t, 31*time.Second, time.Since(start))
		require.Len(t, logs.All(), 5)
		for _, record := range logs.All() {
			fields := record.ContextMap()
			require.Equal(t, "register consumer notifications", fields["operation"])
			require.Equal(t, natsgo.ErrDisconnected.Error(), fields["error"])
		}
	})
}

func TestCoreOutboxRegistrationCapsBackoffUntilShutdown(t *testing.T) {
	// Serial: uses the shard's NATS, whose stream and consumer names are fixed.
	synctest.Test(t, func(t *testing.T) {
		startup, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		var attempts []time.Duration
		got, err := retryBrokerStartup(startup, "register consumer notifications", zap.NewNop(), func(context.Context) (*natsadapter.Consumer, error) {
			attempts = append(attempts, time.Since(start))
			if len(attempts) == 8 {
				cancel()
			}
			return nil, natsgo.ErrDisconnected
		})
		require.Nil(t, got)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, []time.Duration{0, time.Second, 3 * time.Second, 7 * time.Second, 15 * time.Second, 31 * time.Second, 61 * time.Second, 91 * time.Second}, attempts)
	})
}

func TestCoreOutboxRegistrationRejectsPermanentError(t *testing.T) {
	// Serial: uses the shard's NATS, whose stream and consumer names are fixed.
	attempts := 0
	got, err := retryBrokerStartup(t.Context(), "register consumer notifications", zap.NewNop(), func(context.Context) (*natsadapter.Consumer, error) {
		attempts++
		return nil, natsgo.ErrAuthorization
	})
	require.Nil(t, got)
	require.ErrorIs(t, err, natsgo.ErrAuthorization)
	require.Equal(t, 1, attempts)
}

func TestCoreRemainsUnreadyUntilLateNATSRegisters(t *testing.T) {
	// Serial: starts its own service containers.
	if config.IntegrationNATSURL() == "" {
		t.Skip("NATS_URL required for JetStream integration")
	}
	port := runtimeStartupPort(t)
	url := fmt.Sprintf("nats://127.0.0.1:%d", port)
	public, internal := unusedCoreAddress(t), unusedCoreAddress(t)
	logCore, logs := observer.New(zap.WarnLevel)
	logger := zap.New(logCore)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	const capability = "late-start"
	go func() {
		done <- serveCoreStartup(ctx, public, internal, logger, func(ctx context.Context, serve coreServe) error {
			broker, closeBroker, err := connectBroker(ctx, url, logger)
			if err != nil {
				return err
			}
			defer closeBroker()
			outbox := coreOutbox{
				bindings: []kind.Binding{{Owner: "core", Capability: capability, Handler: "fixture", Kind: "fixture.late.v1"}},
				handlers: map[string]app.ConsumerHandler{"fixture": &app.NotificationConsumer{}},
				backoff:  []time.Duration{time.Second},
			}
			relay := testRelayStore(func(context.Context, int32, func(context.Context, app.OutboxMessage) error) (int, error) {
				return 0, nil
			})
			return serveWithOutbox(ctx, relay, outbox, broker, logger, func(ctx context.Context) error {
				ready := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
				return serve(ctx, ready, ready)
			})
		})
	}()
	defer func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("core startup did not shut down")
		}
	}()

	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	status := func(path string) int {
		response, err := client.Get("http://" + path)
		if err != nil {
			return 0
		}
		_ = response.Body.Close()
		return response.StatusCode
	}
	require.Eventually(t, func() bool {
		return status(public+"/healthz") == http.StatusServiceUnavailable &&
			status(public+"/graphql") == http.StatusServiceUnavailable &&
			status(internal+"/internal/probe") == http.StatusServiceUnavailable &&
			logs.FilterMessage("NATS startup failed, retrying").Len() > 0
	}, 5*time.Second, 20*time.Millisecond)

	runtimeStartupNATSOnPort(t, port)
	require.Eventually(t, func() bool {
		return status(public+"/healthz") == http.StatusOK && status(internal+"/internal/probe") == http.StatusOK
	}, 15*time.Second, 20*time.Millisecond)
	conn, err := natsgo.Connect(url)
	require.NoError(t, err)
	defer conn.Close()
	js, err := jetstream.New(conn)
	require.NoError(t, err)
	_, err = js.Consumer(ctx, natsadapter.StreamName, capability)
	require.NoError(t, err)
}

// testBroker is the one NATS client run() connects before building the store, closed when the test ends.
func testBroker(t *testing.T, url string) *natsadapter.Client {
	t.Helper()
	startup, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	broker, closeBroker, err := connectBroker(startup, url, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(closeBroker)
	return broker
}

func TestOutboxDeclaredExpiry(t *testing.T) {
	// Serial: uses the shard's NATS, whose stream and consumer names are fixed.
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	source := pgscope.New(pool)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	ctx = app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
	const ordinary, registration = "space.created.v1", "identity.registered.v1"
	const verified, security = "identity.email_verified.v1", "identity.deactivate.v1"
	_, err = pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{retention,published_max_age_seconds}','20')
	WHERE kind='outbox' AND namespace||'.'||name IN ($1,$2,$3)`, ordinary, registration, verified)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE attribute_type SET options=options-'pending_capabilities'
	WHERE kind='outbox' AND namespace='space' AND name='created.v1'`)
	require.NoError(t, err)
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	registry.DisableOutboxBindings(search.ProjectionCapability, search.ReindexCapability)
	store.SetRegistry(registry)

	url := config.IntegrationNATSURL()
	require.NotEmpty(t, url)
	broker, err := natsadapter.Connect(ctx, url, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() {
		shutdown, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, broker.Close(shutdown))
	})
	conn, err := natsgo.Connect(url)
	require.NoError(t, err)
	defer conn.Close()
	js, err := jetstream.New(conn)
	require.NoError(t, err)
	aggregate := uuid.New()
	_, err = pool.Exec(ctx, `SELECT setval(pg_get_serial_sequence('outbox','id'), ('x'||substr(md5($1),1,12))::bit(48)::bigint * 1000 + 1, false)`, aggregate.String())
	require.NoError(t, err)
	insert := func(name string, age int, published, complete bool) int64 {
		t.Helper()
		var id int64
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox
			(kind,aggregate_id,payload,created_at,published_at,notification_intake_complete)
			SELECT $1,$2,'{}',moment,CASE WHEN $4::boolean THEN moment END,$5
			FROM (SELECT now()-make_interval(secs=>$3::int) AS moment) t RETURNING id`,
			name, aggregate, age, published, complete).Scan(&id))
		return id
	}
	unpublished := insert(ordinary, 60, false, false)
	unresolved := insert(ordinary, 60, true, false)
	resolved := insert(ordinary, 60, true, true)
	pending := insert(registration, 60, true, true)
	persistent := insert(security, 60, false, false)
	// Notifications acknowledges an old event while the independent claim consumer is unavailable.
	const expiredAge = int((8 * 24 * time.Hour) / time.Second)
	mixed := insert(verified, expiredAge, true, false)
	geo := insert(app.AboutLocationChanged, expiredAge, true, false)
	report := insert("document.office_created.v1", expiredAge, true, false)
	worker := app.NotificationConsumer{Apply: store.MaterializeNotification, Actor: core, Logger: zap.NewNop()}
	require.NoError(t, worker.Handle(ctx, app.OutboxMessage{ID: mixed, Kind: verified, AggregateID: aggregate}))
	var intakeComplete bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT notification_intake_complete FROM outbox WHERE id=$1`, mixed).Scan(&intakeComplete))
	require.True(t, intakeComplete)
	_, err = pool.Exec(ctx, "ALTER TABLE audit_entry RENAME TO unavailable_audit")
	require.NoError(t, err)
	published, err := store.PublishBatch(ctx, 100, broker.Publish)
	require.Error(t, err)
	require.Zero(t, published)
	require.Error(t, store.SweepExpiredPublishedOutbox(ctx))
	var retained int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1`, aggregate).Scan(&retained))
	require.Equal(t, 8, retained)
	_, err = pool.Exec(ctx, "ALTER TABLE unavailable_audit RENAME TO audit_entry")
	require.NoError(t, err)
	fresh := insert(ordinary, 5, false, false)
	result, err := store.PublishBatch(ctx, 100, broker.Publish)
	require.NoError(t, err)
	require.Equal(t, 2, result)
	require.NoError(t, withNotificationRuntime(ctx, store, nil, time.Hour, zap.NewNop(), func(ctx context.Context) error {
		require.EventuallyWithT(t, func(check *assert.CollectT) {
			var rows int
			assert.NoError(check, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1`, aggregate).Scan(&rows))
			assert.Equal(check, 2, rows)
		}, 5*time.Second, 25*time.Millisecond)
		return nil
	}))
	var remaining []int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(id ORDER BY id) FROM outbox WHERE aggregate_id=$1`, aggregate).Scan(&remaining))
	require.Equal(t, []int64{persistent, fresh}, remaining)
	var abandoned []int64
	var attributed int
	require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg((payload->>'outbox_id')::bigint ORDER BY (payload->>'outbox_id')::bigint),
    count(*) FILTER (WHERE initiator_id=$2 AND effective_actor_id=$2)
FROM audit_entry WHERE subject_id=$1 AND category='outbox' AND action='abandoned'`, aggregate, core).Scan(&abandoned, &attributed))
	require.Equal(t, len(abandoned), attributed)
	// Abandoned: unpublished past its lifetime, or published with notification intake never completed. The normal
	// expiry of the other published rows writes no audit, whatever their other consumers (#413).
	require.Equal(t, []int64{unpublished, unresolved}, abandoned)
	require.NotContains(t, remaining, resolved)
	require.NotContains(t, remaining, pending)
	require.NotContains(t, remaining, mixed)
	require.NotContains(t, remaining, geo)
	require.NotContains(t, remaining, report)

	stream, err := js.Stream(ctx, natsadapter.StreamName)
	require.NoError(t, err)
	timedSubject := "alkemio." + ordinary + "." + aggregate.String()
	// A message expires one lifetime after its row's creation, when an unpublished row would be abandoned, so no copy
	// outlives its row: fifteen seconds for the fresh row, written five seconds before publication with a twenty-second
	// lifetime. The security command that kept retrying has no TTL.
	ttl := func(subject string) time.Duration {
		message, err := stream.GetLastMsgForSubject(ctx, subject)
		require.NoError(t, err)
		lifetime, err := time.ParseDuration(message.Header.Get(natsgo.MsgTTLHdr))
		require.NoError(t, err)
		return lifetime
	}
	require.InDelta(t, (15 * time.Second).Seconds(), ttl(timedSubject).Seconds(), 1.5)
	persisted, err := stream.GetLastMsgForSubject(ctx, "alkemio."+security+"."+aggregate.String())
	require.NoError(t, err)
	require.Empty(t, persisted.Header.Get(natsgo.MsgTTLHdr))
	before, err := stream.GetLastMsgForSubject(ctx, timedSubject)
	require.NoError(t, err)

	late := app.OutboxMessage{ID: unpublished, Kind: ordinary, AggregateID: aggregate, Payload: json.RawMessage(`{}`), ExpiresAt: time.Now().Add(-time.Second)}
	require.ErrorContains(t, broker.Publish(ctx, late), "crossed its broker deadline")
	after, err := stream.GetLastMsgForSubject(ctx, timedSubject)
	require.NoError(t, err)
	require.Equal(t, before.Sequence, after.Sequence, "a refused publish adds no message")

	_, err = pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{retention,published_max_age_seconds}','-1')
	WHERE kind='outbox' AND namespace='space' AND name='created.v1'`)
	require.NoError(t, err)
	_, err = postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.ErrorContains(t, err, "retention.published_max_age_seconds")
}

// recordingHandler hands each delivered message to a test.
type recordingHandler func(context.Context, app.OutboxMessage) error

func (h recordingHandler) Handle(ctx context.Context, message app.OutboxMessage) error {
	return h(ctx, message)
}

// A security command reaches its consumer however long the consumer is down (outbox-contract, user 2026-10-23): it
// retries until published, its broker message carries no TTL, and its row stays for the consumer's source check
// (missing, the consumer would dead-letter it).
func TestSecurityCommandWaitsForItsConsumer(t *testing.T) {
	// Serial: starts its own NATS, so the stream holds only this message.
	const security = "identity.deactivate.v1"
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core}), 30*time.Second)
	defer cancel()
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	url := runtimeStartupNATS(t)
	broker := testBroker(t, url)

	// Written eight days ago and published only now, then swept eight days after its publication: its consumer has
	// been down the whole time.
	var id int64
	var aggregate uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload,created_at)
		VALUES($1,gen_random_uuid(),'{}',now()-interval '8 days') RETURNING id,aggregate_id`, security).Scan(&id, &aggregate))
	published, err := store.PublishBatch(ctx, 100, broker.Publish)
	require.NoError(t, err)
	require.Equal(t, 1, published)
	_, err = pool.Exec(ctx, `UPDATE outbox SET published_at=now()-interval '8 days' WHERE id=$1`, id)
	require.NoError(t, err)
	require.NoError(t, store.SweepExpiredPublishedOutbox(ctx))
	var kept int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE id=$1`, id).Scan(&kept))
	require.Equal(t, 1, kept, "the row stays for the consumer's source check")

	conn, err := natsgo.Connect(url)
	require.NoError(t, err)
	defer conn.Close()
	js, err := jetstream.New(conn)
	require.NoError(t, err)
	stream, err := js.Stream(ctx, natsadapter.StreamName)
	require.NoError(t, err)
	message, err := stream.GetLastMsgForSubject(ctx, "alkemio."+security+"."+aggregate.String())
	require.NoError(t, err)
	require.Empty(t, message.Header.Get(natsgo.MsgTTLHdr), "the broker keeps a security command until it is consumed")

	// The consumer comes back and gets it.
	delivered := make(chan int64, 1)
	consumer, err := broker.Consumer(ctx, "identity-returns", []kind.Binding{{Kind: security}},
		recordingHandler(func(_ context.Context, message app.OutboxMessage) error {
			delivered <- message.ID
			return nil
		}), store, []time.Duration{time.Second})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- consumer.Run(ctx) }()
	select {
	case got := <-delivered:
		require.Equal(t, id, got)
	case <-time.After(10 * time.Second):
		var quarantined []string
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT coalesce(array_agg(payload->>'error'),'{}') FROM audit_entry
			WHERE category='outbox' AND action='dead_letter'`).Scan(&quarantined))
		t.Fatalf("the returning consumer did not get the security command; dead letters: %q", quarantined)
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestCoreOutboxRelayPublishesOnceAndRetainsSource(t *testing.T) {
	// Serial: uses the shard's NATS, whose stream and consumer names are fixed.
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	url := config.IntegrationNATSURL()
	require.NotEmpty(t, url, "NATS_URL required")
	aggregate := uuid.New()
	const kind = "fixture.relay.v1"
	const payload = `{"authoring":false}`
	subject := "alkemio." + kind + "." + aggregate.String()
	// Other isolated database fixtures share this test broker.
	_, err := pool.Exec(ctx, `SELECT setval(pg_get_serial_sequence('outbox','id'), ('x'||substr(md5($1),1,12))::bit(48)::bigint * 1000 + 1, false)`, aggregate.String())
	require.NoError(t, err)
	var ids [2]int64
	for i := range ids {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind, aggregate_id, payload) VALUES ($1, $2, $3) RETURNING id`, kind, aggregate, payload).Scan(&ids[i]))
	}
	logsCore, logs := observer.New(zap.WarnLevel)
	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	lost := false
	withLostAck := testRelayStore(func(ctx context.Context, limit int32, publish func(context.Context, app.OutboxMessage) error) (int, error) {
		if lost {
			return store.PublishBatch(ctx, limit, publish)
		}
		lost = true
		return store.PublishBatch(ctx, 1, func(ctx context.Context, message app.OutboxMessage) error {
			if err := publish(ctx, message); err != nil {
				return err
			}
			return errors.New("publisher lost the broker acknowledgement")
		})
	})

	conn, err := natsgo.Connect(url)
	require.NoError(t, err)
	defer conn.Close()
	js, err := jetstream.New(conn)
	require.NoError(t, err)
	require.NoError(t, serveWithOutbox(ctx, withLostAck, coreOutbox{}, testBroker(t, url), zap.New(logsCore), func(ctx context.Context) error {
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			var retained []int64
			err := pool.QueryRow(ctx, `SELECT array_agg(id ORDER BY id) FROM outbox WHERE aggregate_id=$1 AND published_at IS NOT NULL`, aggregate).Scan(&retained)
			require.NoError(collect, err)
			require.Equal(collect, ids[:], retained)
		}, 8*time.Second, 25*time.Millisecond)
		failures := logs.FilterMessage("outbox relay batch failed").All()
		require.Len(t, failures, 1)
		require.Contains(t, failures[0].ContextMap()["error"], "publisher lost the broker acknowledgement")
		stream, err := js.Stream(ctx, natsadapter.StreamName)
		require.NoError(t, err)
		info, err := stream.Info(ctx, jetstream.WithSubjectFilter(subject))
		require.NoError(t, err)
		require.EqualValues(t, len(ids), info.State.Subjects[subject], "the retried publication is deduplicated")
		last, err := stream.GetLastMsgForSubject(ctx, subject)
		require.NoError(t, err)
		var event natsadapter.Envelope
		require.NoError(t, json.Unmarshal(last.Data, &event))
		require.Equal(t, ids[1], event.OutboxID, "the later pending ID follows the retried row")
		require.Equal(t, strconv.FormatInt(event.OutboxID, 10)+":0", last.Header.Get(natsgo.MsgIdHdr))
		require.JSONEq(t, payload, string(event.Payload))
		return nil
	}))
}

// One relay run publishes the whole backlog, not one page of it: a burst does not wait a tick per hundred rows.
func TestCoreOutboxRelayRunPublishesTheWholeBacklog(t *testing.T) {
	// Serial: uses the shard's NATS, whose stream and consumer names are fixed.
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	url := config.IntegrationNATSURL()
	require.NotEmpty(t, url, "NATS_URL required")
	aggregate := uuid.New()
	// Other isolated database fixtures share this test broker.
	_, err := pool.Exec(ctx, `SELECT setval(pg_get_serial_sequence('outbox','id'), ('x'||substr(md5($1),1,12))::bit(48)::bigint * 1000 + 1, false)`, aggregate.String())
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO outbox(kind, aggregate_id, payload) SELECT 'fixture.relay.v1', $1, '{}' FROM generate_series(1, 1000)`, aggregate)
	require.NoError(t, err)
	relay := &app.RelayService{Store: postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy()), Publisher: testBroker(t, url)}
	published, err := relay.Run(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, published, 1000)
	var pending int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND published_at IS NULL`, aggregate).Scan(&pending))
	require.Zero(t, pending, "every row of the backlog is published by the one run")
}

type publisherFunc func(context.Context, app.OutboxMessage) error

func (f publisherFunc) Publish(ctx context.Context, message app.OutboxMessage) error {
	return f(ctx, message)
}

// A relay batch takes as long as its broker does: an acknowledgement that comes after six seconds still publishes the row.
func TestCoreOutboxRelayWaitsForASlowBroker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		logCore, logs := observer.New(zap.WarnLevel)
		published := 0
		store := testRelayStore(func(ctx context.Context, _ int32, publish func(context.Context, app.OutboxMessage) error) (int, error) {
			if published > 0 {
				cancel()
				return 0, nil
			}
			if err := publish(ctx, app.OutboxMessage{ID: 1}); err != nil {
				return 0, err
			}
			published++
			return 1, nil
		})
		slow := publisherFunc(func(ctx context.Context, _ app.OutboxMessage) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(6 * time.Second):
				return nil
			}
		})
		runOutboxRelay(ctx, &app.RelayService{Store: store, Publisher: slow}, zap.New(logCore))
		require.Equal(t, 1, published)
		require.Zero(t, logs.FilterMessage("outbox relay batch failed").Len())
	})
}
