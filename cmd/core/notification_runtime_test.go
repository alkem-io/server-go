package main

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/oauth2"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/push"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

var fixtureDeliveryPolicy = app.NotificationDeliveryPolicy{Attempts: 5, MaxAgeSeconds: 86400}

func emptyTestEmailBlacklist(context.Context, string) (bool, error) {
	return false, nil
}

func init() {
	render := func(_ context.Context, input kind.NotificationRenderInput) (json.RawMessage, error) {
		if input.Channel == "email" {
			return json.Marshal([]byte("Subject: Test notification\r\n\r\nMounted delivery\r\n"))
		}
		return input.Event.Payload, nil
	}
	kind.RegisterNotification("fixture_digest", kind.NotificationHandler{
		Resolve: func(_ context.Context, event kind.OutboxEvent, _ string, _ kind.NotificationReads) (kind.NotificationAudience, kind.NotificationRenderer, error) {
			return kind.NotificationAudience{Recipients: []uuid.UUID{event.AggregateID}}, render, nil
		},
		Due: func(ctx context.Context, input kind.NotificationRenderInput, _ string, _ kind.NotificationReads) (json.RawMessage, error) {
			return render(ctx, input)
		},
	})
}

func notificationWorkerFixture(t *testing.T, deployment config.CorePolicy) (context.Context, *pgxpool.Pool, *postgres.Store, uuid.UUID) {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deployment)
	id, err := coreServiceActor(t.Context(), store)
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: id, Effective: id})
	var recipient uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Notification','User','Notification User')->>'user_id')::uuid`,
		uuid.NewString()+"@example.test").Scan(&recipient))
	return ctx, pool, store, recipient
}

func configureCoreNotificationFixture(t *testing.T, cfg *config.Config, smtpAddress string) {
	t.Helper()
	private, public, err := webpush.GenerateVAPIDKeys()
	require.NoError(t, err)
	if smtpAddress == "" {
		// Startup-only fixtures use a closed local port. Delivery tests supply their own mail sink.
		smtpAddress = "127.0.0.1:1"
	}
	cfg.Public.Boot.VAPIDPublicKey = &public
	cfg.Notifications.WebPush.Subject, cfg.Notifications.WebPush.PrivateKey = "notifications@example.test", private
	cfg.Notifications.SMTP.Address, cfg.Notifications.SMTP.From = smtpAddress, "notifications@example.test"
	cfg.Notifications.SupportEmail = "support@example.test"
}

func TestNotificationRuntimeMount(t *testing.T) {
	// Serial: uses the shard's NATS, whose stream and consumer names are fixed.
	ctx, pool, store, recipient := notificationWorkerFixture(t, config.DefaultCorePolicy())
	_, err := pool.Exec(ctx, `UPDATE attribute_type SET options=options #- '{bindings,notifications}'
WHERE kind='outbox' AND options->'bindings' ? 'notifications'`)
	require.NoError(t, err)
	publicKey := "fixture-public-vapid-key"
	var cfg config.Config
	cfg.Public.KratosPublicBaseURL = "https://identity.example.test"
	cfg.Public.Boot.AuthProviders = []string{}
	cfg.Public.Boot.VAPIDPublicKey = &publicKey
	cfg.Public.Boot.Links = json.RawMessage(`[
{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},
{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},
{"key":"domain","url":"https://example.test"}]`)
	services, err := buildSpacesServices(ctx, pool, store, &cfg, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, services.loadPublicConfig(ctx, store, &cfg))
	require.Nil(t, services.notificationDelivery)
	api := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: services.Services}, Directives: resolver.Directives(),
	}), false, false)
	ctx = app.WithActor(ctx, app.ActorContext{Requester: recipient, Effective: recipient})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewBufferString(`{"query":"{config{vapidPublicKey} notifications{edges{node{id}}}}"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	api.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	var result struct {
		Data   json.RawMessage
		Errors []json.RawMessage
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.Empty(t, result.Errors)
	require.JSONEq(t, `{"config":{"vapidPublicKey":"fixture-public-vapid-key"},"notifications":{"edges":[]}}`, string(result.Data))

	t.Run("ActiveEmailFlowsThroughSMTP", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO attribute_type(namespace,name,kind,governs,value_schema,options) VALUES
		 ('fixture','digest.v1','outbox','payload','{"type":"object"}',
		   '{"bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"construction","retention":"1d","replay":false}},
		     "retention":{"published_max_age_seconds":604800}}'),
		 ('fixture','fixture_digest','notification','value','{}',
		   '{"source_kinds":["fixture.digest.v1"],"category":"messages","channels":["email"],
		     "defaults":{"email":true},"debounce":{"email":{"mode":"immediate"}}}')`)
		require.NoError(t, err)
		active, err := buildSpacesServices(ctx, pool, store, &cfg, zap.NewNop())
		require.NoError(t, err)
		require.ErrorContains(t, active.loadPublicConfig(ctx, store, &cfg), "email requires SMTP")

		listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, listener.Close()) })
		const from = "test@example.test"
		cfg.Notifications.SMTP.Address, cfg.Notifications.SMTP.From = listener.Addr().String(), from
		active.outbox.backoff = []time.Duration{time.Second}
		options := active.notificationOptions
		active.notificationOptions = json.RawMessage(`{}`)
		require.ErrorContains(t, active.loadPublicConfig(ctx, store, &cfg), "positive attempts and delivery_max_age_seconds")
		active.notificationOptions = options
		require.NoError(t, active.loadPublicConfig(ctx, store, &cfg))
		require.NotNil(t, active.notificationDelivery)
		require.Equal(t, fixtureDeliveryPolicy, active.notificationDelivery.Policy)
		// NOTIFICATIONS_DISABLED removes the intake binding and with it the worker.
		off := cfg
		off.Notifications.Disabled = true
		disabled, err := buildSpacesServices(ctx, pool, store, &off, zap.NewNop())
		require.NoError(t, err)
		intake := func(b kind.Binding) bool { return b.Capability == app.NotificationCapability }
		require.True(t, slices.ContainsFunc(active.outbox.bindings, intake))
		require.False(t, slices.ContainsFunc(disabled.outbox.bindings, intake))
		require.NoError(t, disabled.loadPublicConfig(ctx, store, &off))
		require.Nil(t, disabled.notificationDelivery)
		var to string
		require.NoError(t, pool.QueryRow(ctx, `SELECT email FROM "user" WHERE id=$1`, recipient).Scan(&to))
		_, err = pool.Exec(ctx, `SELECT setval(pg_get_serial_sequence('outbox','id'),('x'||substr(md5($1),1,12))::bit(48)::bigint * 1000 + 1,false)`, recipient.String())
		require.NoError(t, err)
		var outboxID int64
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('fixture.digest.v1',$1,'{}') RETURNING id`, recipient).Scan(&outboxID))
		providerKey := (app.NotificationDelivery{OutboxID: outboxID, Purpose: "fixture_digest", DestinationKey: recipient.String(), Channel: "email"}).ProviderKey()
		messageID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(providerKey))
		mail := make(chan error, 1)
		go func() {
			mail <- receiveMountedNotification(listener, from, to, messageID, "Test notification", "Mounted delivery\n")
		}()

		broker := config.IntegrationNATSURL()
		require.NotEmpty(t, broker, "NATS_URL required")
		require.NoError(t, serveWithOutbox(ctx, store, active.outbox, testBroker(t, broker), zap.NewNop(), func(ctx context.Context) error {
			return withNotificationRuntime(ctx, store, active.notificationDelivery, time.Second, zap.NewNop(), func(ctx context.Context) error {
				require.EventuallyWithT(t, func(c *assert.CollectT) {
					var sent bool
					err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM notification_delivery WHERE outbox_id=$1
					 AND state='sent' AND attempts=1 AND destination IS NULL AND payload IS NULL)`, outboxID).Scan(&sent)
					assert.NoError(c, err)
					assert.True(c, sent)
				}, 8*time.Second, 25*time.Millisecond)
				return <-mail
			})
		}))
	})
}

func assertSecondFactorNoticeSent(t *testing.T, pool *pgxpool.Pool, store *postgres.Store, recipient uuid.UUID, observed time.Time) {
	t.Helper()
	const source = "identity.second_factor_changed.v1"
	const from, currentEmail = "notifications@example.test", "factor-current@example.test"
	const subject = "Security alert: two-step verification on your Alkemio account was changed"
	const origin = "https://alkemio.example.test"
	core, err := coreServiceActor(t.Context(), store)
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	fact := app.OutboxMessage{Kind: source, AggregateID: recipient}
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM outbox WHERE kind=$1 AND aggregate_id=$2 AND (payload->>'capture_position')::timestamptz=$3`,
		fact.Kind, fact.AggregateID, observed).Scan(&fact.ID))
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	var bindings []kind.Binding
	for _, binding := range registry.Bindings {
		if binding.Kind == source && binding.Capability == app.NotificationCapability {
			bindings = append(bindings, binding)
		}
	}
	require.Len(t, bindings, 1)
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	providers := config.NotificationProviders{}
	providers.SMTP.Address, providers.SMTP.From = listener.Addr().String(), from
	worker, err := notificationDeliveryWorker(ctx, store, bindings, providers, nil, origin, matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.NoError(t, err)
	worker.Policy = fixtureDeliveryPolicy
	consumer := &app.NotificationConsumer{Apply: store.MaterializeNotification, Actor: core, Logger: zap.NewNop(), Origin: origin}
	outbox := coreOutbox{bindings: bindings, handlers: map[string]app.ConsumerHandler{app.NotificationHandlerName: consumer},
		deadLetters: store, backoff: []time.Duration{time.Second}}

	_, err = pool.Exec(ctx, `UPDATE "user" SET email=$2 WHERE id=$1`, recipient, currentEmail)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
	SELECT $1,id,false,false,false FROM attribute_type WHERE namespace='core' AND name='second_factor_changed' AND kind='notification' ON CONFLICT DO NOTHING`, recipient)
	require.NoError(t, err)
	key := (app.NotificationDelivery{OutboxID: fact.ID, Purpose: "second_factor_changed", DestinationKey: recipient.String(), Channel: "email"}).ProviderKey()
	mail := make(chan error, 1)
	go func() {
		mail <- receiveMountedNotification(listener, from, currentEmail, uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)), subject,
			observed.UTC().Format("02/01/2006, 15:04:05 UTC"), "If you did this, or asked Alkemio support to")
	}()
	// Separate fixture databases reuse outbox IDs, which JetStream deduplicates per stream.
	broker := testBroker(t, runtimeStartupNATS(t))
	require.NoError(t, serveWithOutbox(ctx, store, outbox, broker, zap.NewNop(), func(ctx context.Context) error {
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			var complete bool
			err := pool.QueryRow(ctx, `SELECT bool_and(notification_intake_complete) FROM outbox WHERE kind=$1 AND aggregate_id=$2`,
				fact.Kind, fact.AggregateID).Scan(&complete)
			assert.NoError(c, err)
			assert.True(c, complete)
		}, 8*time.Second, 25*time.Millisecond)
		// A drain sends every due notice, and the receiver takes this fact's alone: the earlier changes' notices go.
		_, err := pool.Exec(ctx, `DELETE FROM notification_delivery WHERE outbox_id<>$1`, fact.ID)
		require.NoError(t, err)
		require.NoError(t, worker.Drain(ctx))
		require.NoError(t, consumer.Handle(ctx, fact))
		var channels []string
		require.NoError(t, pool.QueryRow(ctx, `SELECT ARRAY(SELECT channel||':'||state FROM notification_delivery WHERE outbox_id=$1)`, fact.ID).Scan(&channels))
		require.Equal(t, []string{"email:sent"}, channels)
		return <-mail
	}))
}

func receiveMountedNotification(listener net.Listener, from, to string, expectedID uuid.UUID, subject string, content ...string) error {
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	wire := textproto.NewConn(conn)
	defer func() { _ = wire.Close() }()
	if err := wire.PrintfLine("220 smtp.example.test"); err != nil {
		return err
	}
	for _, step := range []struct{ command, reply string }{
		{"EHLO localhost", "250 smtp.example.test"},
		{"MAIL FROM:<" + from + ">", "250 sender accepted"},
		{"RCPT TO:<" + to + ">", "250 recipient accepted"},
		{"DATA", "354 send the notification"},
	} {
		line, err := wire.ReadLine()
		if err != nil {
			return err
		}
		if line != step.command {
			return fmt.Errorf("unexpected SMTP command %q", strings.Fields(line))
		}
		if err := wire.PrintfLine("%s", step.reply); err != nil {
			return err
		}
	}
	body, err := wire.ReadDotBytes()
	if err != nil {
		return err
	}
	message, err := mail.ReadMessage(bytes.NewReader(body))
	if err != nil {
		return err
	}
	rendered, err := io.ReadAll(quotedprintable.NewReader(message.Body))
	if err != nil {
		return err
	}
	if message.Header.Get("Message-ID") != fmt.Sprintf("<%s@notification.invalid>", expectedID) ||
		message.Header.Get("Subject") != subject ||
		message.Header.Get("From") != "<"+from+">" || message.Header.Get("To") != "<"+to+">" {
		return errors.New("SMTP did not receive the rendered notification with its stable Message-ID")
	}
	if slices.ContainsFunc(content, func(text string) bool { return !bytes.Contains(rendered, []byte(text)) }) {
		return errors.New("SMTP notification is missing expected content")
	}
	return wire.PrintfLine("250 queued")
}

func TestNotificationStartupBacklogDeliversContact(t *testing.T) {
	// Serial: starts its own service containers.
	const registration, contact = "identity.registered.v1", "contact.message.v1"
	const origin, from, body = "https://example.test", "notifications@example.test", "Contact after startup"
	ctx, pool, store, recipient := notificationWorkerFixture(t, config.DefaultCorePolicy())
	logger := zap.NewNop()
	worker := &app.NotificationConsumer{Apply: store.MaterializeNotification, Actor: app.ActorFrom(ctx).Effective, Logger: logger, Origin: origin}
	handlers := map[string]app.ConsumerHandler{app.NotificationHandlerName: worker}
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	var bindings []kind.Binding
	for _, binding := range registry.Bindings {
		if binding.Capability == app.NotificationCapability && (binding.Kind == registration || binding.Kind == contact) {
			bindings = append(bindings, binding)
		}
	}
	require.Len(t, bindings, 2)
	var sender uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Startup','Sender','Startup Sender')->>'user_id')::uuid`,
		uuid.NewString()+"@example.test").Scan(&sender))
	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, recipient)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
	SELECT $1,id,true,false,false FROM attribute_type WHERE namespace='core' AND name='platform_admin_user_profile_created'`, recipient)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO outbox(kind,aggregate_id,payload)
	SELECT $1,$2,jsonb_build_object('refs',jsonb_build_object('actors',ARRAY[$2::uuid],'subjects','[]'::jsonb),
	  'attribution',jsonb_build_object('effective',$2::uuid),'actor_facts','{}'::jsonb)
	FROM generate_series(1,256)`, registration, sender)
	require.NoError(t, err)
	settings := app.SettingsService{Tx: store}
	recipientContext := app.WithActor(ctx, app.ActorContext{Requester: recipient, Effective: recipient})
	_, err = settings.SetSetting(recipientContext, recipient, "core", "email_contact", json.RawMessage("true"))
	require.NoError(t, err)
	service := app.ContactMessageService{Tx: store, Acting: store}
	require.NoError(t, service.Send(app.WithActor(ctx, app.ActorContext{Requester: sender, Effective: sender}), recipient, body, nil))
	var to string
	var id int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT o.id,u.email FROM outbox o JOIN "user" u ON u.id=o.aggregate_id WHERE o.kind=$1`, contact).Scan(&id, &to))
	var handle string
	require.NoError(t, pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, recipient).Scan(&handle))
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	var cfg config.Config
	configureCoreNotificationFixture(t, &cfg, listener.Addr().String())
	delivery, err := notificationDeliveryWorker(ctx, store, bindings, cfg.Notifications, cfg.Public.Boot.VAPIDPublicKey, origin, matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.NoError(t, err)
	delivery.Policy = fixtureDeliveryPolicy
	key := (app.NotificationDelivery{OutboxID: id, Purpose: "message_received", DestinationKey: recipient.String(), Channel: "email"}).ProviderKey()
	mail := make(chan error, 1)
	go func() {
		mail <- receiveMountedNotification(listener, from, to, uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)),
			"Startup Sender sent you a message!", body, origin+"/user/"+handle+"/settings/notifications")
	}()
	outbox := coreOutbox{bindings: bindings, handlers: handlers, deadLetters: store, backoff: []time.Duration{time.Second}}
	require.NoError(t, serveWithOutbox(ctx, store, outbox, testBroker(t, runtimeStartupNATS(t)), logger, func(ctx context.Context) error {
		return withNotificationRuntime(ctx, store, delivery, time.Hour, logger, func(ctx context.Context) error {
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				var completed, inbox, sent int
				err := pool.QueryRow(ctx, `SELECT
					(SELECT count(*) FROM outbox WHERE kind=$1 AND notification_intake_complete),
					(SELECT count(*) FROM notification WHERE outbox_id=$2 AND recipient_id=$3),
					(SELECT count(*) FROM notification_delivery WHERE outbox_id=$2 AND channel='email' AND state='sent' AND attempts=1)`,
					registration, id, recipient).Scan(&completed, &inbox, &sent)
				assert.NoError(c, err)
				assert.Equal(c, []int{256, 1, 1}, []int{completed, inbox, sent})
			}, 25*time.Second, 50*time.Millisecond)
			return <-mail
		})
	}))
}

func TestNotificationPushDispatchKeepsLiveDevicesAndRemovesGoneEndpoints(t *testing.T) {
	t.Parallel()
	ctx, pool, _, recipient := notificationWorkerFixture(t, config.DefaultCorePolicy())
	poolConfig := pool.Config()
	poolConfig.ConnConfig.Tracer = postgres.SQLTracer{}
	traced, err := pgxpool.NewWithConfig(ctx, poolConfig)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := postgres.NewStore(pgscope.New(traced), config.DefaultCorePolicy())
	requests := make(chan string, 16)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		path := request.URL.Path
		requests <- path
		switch path {
		case "/web/current":
			response.WriteHeader(http.StatusCreated)
		case "/web/expired", "/3/device/old-apns":
			response.WriteHeader(http.StatusGone)
		case "/v1/projects/fixture/messages:send":
			response.WriteHeader(http.StatusTooManyRequests)
		default:
			response.WriteHeader(http.StatusBadRequest)
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	private, public, err := webpush.GenerateVAPIDKeys()
	require.NoError(t, err)
	receiver, err := ecdh.P256().GenerateKey(rand.Reader)
	require.NoError(t, err)
	auth := make([]byte, 16)
	_, err = rand.Read(auth)
	require.NoError(t, err)
	keys, err := json.Marshal(app.WebPushKeys{
		Auth: base64.RawURLEncoding.EncodeToString(auth), P256DH: base64.RawURLEncoding.EncodeToString(receiver.PublicKey().Bytes()),
	})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,keys,status,last_active_at)
	 SELECT $1,t.id,d.endpoint,d.keys,'active',now()-interval '2 days'
	 FROM (VALUES ('transport.webpush',$2::text,$3::jsonb),('transport.webpush',$4,$3),
	  ('transport.apns','old-apns',NULL),('transport.fcm','current-fcm',NULL)) d(name,endpoint,keys)
	 JOIN attribute_type t ON t.namespace='push' AND t.name=d.name`, recipient, server.URL+"/web/current", keys, server.URL+"/web/expired")
	require.NoError(t, err)
	var outboxID int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload)
	 VALUES ('fixture.notification.v1',$1,'{}') RETURNING id`, recipient).Scan(&outboxID))
	content := json.RawMessage(`{"title":"Update","body":"A space update","url":"/","eventType":"fixture","tag":"updates"}`)
	_, err = pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload)
	 VALUES($1,'mention',$2,'actor','push',$3)`, outboxID, recipient, content)
	require.NoError(t, err)
	var providers config.NotificationProviders
	providers.WebPush.Subject, providers.WebPush.PrivateKey = "webpush@example.test", private
	apnsKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	apnsDER, err := x509.MarshalECPrivateKey(apnsKey)
	require.NoError(t, err)
	providers.APNs.Key = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: apnsDER})
	providers.APNs.Endpoint = server.URL
	providers.APNs.Topic, providers.APNs.Team, providers.APNs.KeyID = "example.test", "fixture-team", "fixture-key"
	fcmKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	credentials, err := json.Marshal(map[string]string{ // #nosec G101 -- the test generates this key for a synthetic service account.
		"type": "service_account", "client_email": "fixture@example.test", "token_uri": "https://example.test/token",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(fcmKey)})),
	})
	require.NoError(t, err)
	providers.FCM.ServiceAccount, providers.FCM.Project = credentials, "fixture"
	transports, err := loadNotificationTransports(ctx, store, providers, &public, matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.NoError(t, err)
	require.NoError(t, transports.validate(ctx, map[string]bool{"push": true}))
	transports.senders["webpush"] = fixedSender((push.WebPush{Client: server.Client(), Subscriber: providers.WebPush.Subject,
		PublicKey: public, PrivateKey: providers.WebPush.PrivateKey}).Send)
	signing, err := push.APNsTokens(providers.APNs.Team, providers.APNs.KeyID, providers.APNs.Key)
	require.NoError(t, err)
	apns := push.APNs{Client: server.Client(), Endpoint: server.URL, Topic: providers.APNs.Topic, Tokens: signing}
	transports.senders["apns"] = fixedSender(apns.Send)
	transports.senders["fcm"] = fixedSender((push.FCM{Client: server.Client(), Endpoint: server.URL, Project: providers.FCM.Project,
		Tokens: push.SharedTokens(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "fixture-token"}))}).Send)
	worker := app.NotificationDeliveryWorker{Store: store, Send: transports.send, Policy: fixtureDeliveryPolicy}
	stats, idle := &app.SQLStats{}, &app.SQLStats{}
	require.NoError(t, worker.Drain(app.WithSQLStats(ctx, stats)))
	require.NoError(t, worker.Drain(app.WithSQLStats(ctx, idle)))
	require.Equal(t, 6, idle.Controls()) // a drain's recovery, due read and empty claim
	// The push adds its claim, targets and finish (the badge reads outside a transaction), each of the 4 endpoints'
	// reservation and answer of its call (two keyed writes of its progress) and the feedback of the 3 gone or browser
	// endpoints as each settles. FCM fails with calls left, so the push is claimed 3 times more, each its claim, targets,
	// finish and FCM's two writes, the browser that took it skipped, until FCM's calls are used up. Each of the 4 claims
	// is followed, as it settles, by a due read and a claim.
	require.Equal(t, idle.Controls()+2*(3+2*4+3)+2*3*(3+2)+4*4, stats.Controls())
	close(requests)
	var paths []string
	for path := range requests {
		paths = append(paths, path)
	}
	fcm := "/v1/projects/fixture/messages:send"
	require.ElementsMatch(t, []string{"/web/current", "/web/expired", "/3/device/old-apns", fcm, fcm, fcm, fcm}, paths,
		"the endpoints that answered are not called again; the failing one gets its 4 calls")
	var sent bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT state='sent' AND destination IS NULL AND payload IS NULL
	 FROM notification_delivery WHERE outbox_id=$1`, outboxID).Scan(&sent))
	require.True(t, sent)
	var live, expired, removed bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT
	 EXISTS(SELECT FROM push_subscription WHERE endpoint=$1 AND status='active' AND last_active_at>now()-interval '1 day'),
	 EXISTS(SELECT FROM push_subscription WHERE endpoint=$2 AND status='expired'),
	 NOT EXISTS(SELECT FROM push_subscription WHERE endpoint='old-apns')`, server.URL+"/web/current", server.URL+"/web/expired").
		Scan(&live, &expired, &removed))
	require.True(t, live && expired && removed)

	// A deployment can turn on native delivery later. Its pending row remains retryable
	// while the device is bound and that transport has no credentials.
	transports.senders["fcm"] = fixedSender(nil)
	_, err = pool.Exec(ctx, "DELETE FROM push_subscription WHERE user_id=$1 AND endpoint<>'current-fcm'", recipient)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload)
 VALUES($1,'pending_fcm',$2,'actor','push',$3)`, outboxID, recipient, content)
	require.NoError(t, err)
	// Each attempt is a provider failure, retried to the attempt limit, and the device stays bound.
	var failures []error
	worker.Send = func(ctx context.Context, row app.NotificationDelivery) error {
		err := transports.send(ctx, row)
		failures = append(failures, err)
		return err
	}
	require.NoError(t, worker.Drain(ctx))
	require.Len(t, failures, int(fixtureDeliveryPolicy.Attempts))
	require.ErrorIs(t, failures[0], domain.ErrUnavailable)
	assertNotificationDeliveryState(t, ctx, pool, "pending_fcm", "dead_letter", "exhausted", fixtureDeliveryPolicy.Attempts)
	worker.Send = transports.send

	targets, err := store.NotificationPushTargets(ctx, recipient)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	old := targets[0]
	recipientCtx := app.WithActor(ctx, app.ActorContext{Requester: recipient, Effective: recipient})
	notifications := app.NotificationService{Repo: store.Notifications()}
	rebound, err := notifications.SubscribePush(recipientCtx, app.PushRegistration{Transport: "apns", Endpoint: old.Endpoint})
	require.NoError(t, err)
	require.Equal(t, old.ID, rebound.ID)
	require.NoError(t, store.RecordNotificationPush(ctx, app.NotificationPushFeedback{ID: old.ID, Binding: old.Binding, Gone: true}))
	targets, err = store.NotificationPushTargets(ctx, recipient)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, "apns", targets[0].Adapter)
	// Feedback applies to the binding the send read: the same device renewing its registration binds it again, and an
	// answer about the earlier binding leaves it, as it leaves one another actor has taken over since.
	renewed := targets[0]
	again, err := notifications.SubscribePush(recipientCtx, app.PushRegistration{Transport: "apns", Endpoint: renewed.Endpoint})
	require.NoError(t, err)
	require.Equal(t, renewed.ID, again.ID)
	require.NoError(t, store.RecordNotificationPush(ctx, app.NotificationPushFeedback{ID: renewed.ID, Binding: renewed.Binding, Gone: true}))
	targets, err = store.NotificationPushTargets(ctx, recipient)
	require.NoError(t, err)
	require.Len(t, targets, 1, "a stale answer leaves the renewed registration")
	require.NotEqual(t, renewed.Binding, targets[0].Binding, "renewing a registration binds it again")
	var other uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Other','Owner','Other Owner')->>'user_id')::uuid`,
		uuid.NewString()+"@test.invalid").Scan(&other))
	taken, err := notifications.SubscribePush(app.WithActor(ctx, app.ActorContext{Requester: other, Effective: other}),
		app.PushRegistration{Transport: "apns", Endpoint: renewed.Endpoint})
	require.NoError(t, err)
	require.Equal(t, renewed.ID, taken.ID)
	require.NoError(t, store.RecordNotificationPush(ctx, app.NotificationPushFeedback{ID: renewed.ID, Binding: targets[0].Binding, Gone: true}))
	owned, err := store.NotificationPushTargets(ctx, other)
	require.NoError(t, err)
	require.Len(t, owned, 1, "an answer for the earlier owner leaves the registration another actor took over")
	require.NoError(t, store.RecordNotificationPush(ctx, app.NotificationPushFeedback{ID: owned[0].ID, Binding: owned[0].Binding, Gone: true}))
	owned, err = store.NotificationPushTargets(ctx, other)
	require.NoError(t, err)
	require.Empty(t, owned, "its own answer retires it")

	_, err = pool.Exec(ctx, "DELETE FROM push_subscription WHERE user_id=$1", recipient)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload)
 VALUES($1,'comment_reply',$2,'actor','push',$3)`, outboxID, recipient, content)
	require.NoError(t, err)
	require.NoError(t, worker.Drain(ctx))
	assertNotificationDeliveryState(t, ctx, pool, "comment_reply", "suppressed", "endpoint_gone", 1)

	_, err = pool.Exec(ctx, "ALTER TABLE push_subscription RENAME TO unavailable_push_devices")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload)
 VALUES($1,'device_lookup_failed',$2,'actor','push',$3)`, outboxID, recipient, content)
	require.NoError(t, err)
	failures = nil
	worker.Send = func(ctx context.Context, row app.NotificationDelivery) error {
		err := transports.send(ctx, row)
		failures = append(failures, err)
		return err
	}
	require.NoError(t, worker.Drain(ctx))
	require.NotEmpty(t, failures)
	require.NotErrorIs(t, failures[0], app.ErrNotificationEndpointGone, "a failed device read is no gone device")
	assertNotificationDeliveryState(t, ctx, pool, "device_lookup_failed", "dead_letter", "exhausted", fixtureDeliveryPolicy.Attempts)
	// A failed device read keeps what earlier claims saved: a call never answered still ends the push as unknown.
	_, err = pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload,destination)
 VALUES($1,'lookup_failed_after_unknown',$2,'actor','push',$3,jsonb_build_object($4::text,'{"calls":1,"answered":0}'::jsonb))`,
		outboxID, recipient, content, uuid.New())
	require.NoError(t, err)
	require.NoError(t, worker.Drain(ctx))
	assertNotificationDeliveryState(t, ctx, pool, "lookup_failed_after_unknown", "dead_letter", "outcome_unknown", fixtureDeliveryPolicy.Attempts)
	// A failed read beside a device that took the push is tried again, and at the last claim the push is sent.
	_, err = pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload,destination)
 VALUES($1,'lookup_failed_after_acceptance',$2,'actor','push',$3,jsonb_build_object($4::text,'{"calls":1,"answered":1,"outcome":"accepted"}'::jsonb))`,
		outboxID, recipient, content, uuid.New())
	require.NoError(t, err)
	require.NoError(t, worker.Drain(ctx))
	assertNotificationDeliveryState(t, ctx, pool, "lookup_failed_after_acceptance", "sent", "", fixtureDeliveryPolicy.Attempts)
}

func TestNotificationProviderStartupRequiresDeclaredAdapters(t *testing.T) {
	t.Parallel()
	ctx, pool, store, _ := notificationWorkerFixture(t, config.DefaultCorePolicy())
	const event = "fixture.digest.v1"
	bindings := []kind.Binding{{Kind: event, Capability: app.NotificationCapability, Owner: "core"}}
	_, err := pool.Exec(ctx, `INSERT INTO attribute_type(namespace,name,kind,governs,value_schema,options)
 VALUES ('fixture','fixture_digest','notification','value','{}',jsonb_build_object('source_kinds',jsonb_build_array($1::text),'channels',jsonb_build_array('push')))`, event)
	require.NoError(t, err)
	var providers config.NotificationProviders
	_, err = notificationDeliveryWorker(ctx, store, bindings, providers, nil, "https://alkemio.example.test", matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.ErrorContains(t, err, "requires a configured sender")
	appKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	appDER, err := x509.MarshalECPrivateKey(appKey)
	require.NoError(t, err)
	appOnly := providers
	appOnly.Apps = map[string]config.PushApp{"io.alkem.messenger.ios": {Transport: "apns", Topic: "io.alkem.messenger", TeamID: "team",
		KeyID: "key", Endpoint: "https://api.push.apple.com", Key: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: appDER})}}
	_, err = notificationDeliveryWorker(ctx, store, bindings, appOnly, nil, "https://alkemio.example.test", matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.NoError(t, err, "a configured push app alone is a push sender")
	_, err = pool.Exec(ctx, "UPDATE attribute_type SET name='unimplemented' WHERE namespace='fixture' AND name='fixture_digest'")
	require.NoError(t, err)
	_, err = notificationDeliveryWorker(ctx, store, bindings, providers, nil, "https://alkemio.example.test", matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	_, err = pool.Exec(ctx, "UPDATE attribute_type SET name='fixture_digest' WHERE namespace='fixture' AND name='unimplemented'")
	require.NoError(t, err)
	private, public, err := webpush.GenerateVAPIDKeys()
	require.NoError(t, err)
	providers.WebPush.Subject, providers.WebPush.PrivateKey = "fixture@example.test", private
	worker, err := notificationDeliveryWorker(ctx, store, bindings, providers, &public, "https://alkemio.example.test", matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.NoError(t, err)
	require.NotNil(t, worker, "Web Push starts without optional native credentials")
	_, err = pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{adapter}','"unknown"')
WHERE namespace='push' AND name='transport.apns'`)
	require.NoError(t, err)
	_, err = notificationDeliveryWorker(ctx, store, bindings, providers, &public, "https://alkemio.example.test", matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.ErrorContains(t, err, "notification push adapter")
	_, err = notificationDeliveryWorker(ctx, store, []kind.Binding{{Kind: "fixture.missing.v1", Capability: app.NotificationCapability, Owner: "core"}}, providers, nil, "https://alkemio.example.test", matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.ErrorContains(t, err, "has no purpose")
	providers.APNs.Key = []byte("invalid")
	_, err = notificationDeliveryWorker(ctx, store, bindings, providers, &public, "https://alkemio.example.test", matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.ErrorContains(t, err, "P-256 private key")
	providers.APNs.Key = nil
	providers.FCM.ServiceAccount = []byte("{}")
	_, err = notificationDeliveryWorker(ctx, store, bindings, providers, &public, "https://alkemio.example.test", matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.ErrorContains(t, err, "FCM service account")
}

func TestIssuedInvitationStartupRequiresSMTP(t *testing.T) {
	// Serial: reserves a local port.
	ctx, pool, store, inviter := notificationWorkerFixture(t, config.DefaultCorePolicy())
	const origin = "https://alkemio.example.test"
	bindings := []kind.Binding{{Kind: "membership.requested.v1", Capability: app.NotificationCapability, Owner: "core"}}
	var providers config.NotificationProviders
	_, err := notificationDeliveryWorker(ctx, store, bindings, providers, nil, origin, matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.ErrorContains(t, err, "requires SMTP")
	var cfg config.Config
	configureCoreNotificationFixture(t, &cfg, "127.0.0.1:1025")
	providers = cfg.Notifications
	providers.SupportEmail = ""
	_, err = notificationDeliveryWorker(ctx, store, bindings, providers, cfg.Public.Boot.VAPIDPublicKey, origin, matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.ErrorContains(t, err, "organization_invitations.support_email")
	providers.SupportEmail = cfg.Notifications.SupportEmail
	worker, err := notificationDeliveryWorker(ctx, store, bindings, providers, cfg.Public.Boot.VAPIDPublicKey, origin, matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.NoError(t, err)
	require.NotNil(t, worker)

	var space uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Delivery space',
		'{"parent_rights_policy":"inherit","visibility":"active"}'::jsonb,
		(SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "delivery-"+uuid.NewString(), inviter).Scan(&space))
	const address = "synthetic-recipient@example.test"
	var request uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_membership_request(uuidv7(),$1,'platform_invitation',NULL,$2,
		ARRAY['member'::authz_credential_role],'A message',NULL,NULL,$3,now(),NULL,false)`, space, address, inviter).Scan(&request))
	fact, err := json.Marshal(map[string]any{"request_id": request, "attribution": map[string]uuid.UUID{"effective": inviter}})
	require.NoError(t, err)
	var id int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('membership.requested.v1',$1,$2) RETURNING id`, space, fact).Scan(&id))
	row := app.NotificationDelivery{OutboxID: id, Channel: "email", Purpose: "space_community_invitation_user_platform", DestinationKey: "invitation"}
	sent := 0
	transport := notificationTransports{store: store, origin: origin, blocksEmail: emptyTestEmailBlacklist,
		mail: func(_ context.Context, endpoint, key string, _ json.RawMessage, payload json.RawMessage) error {
			sent++
			require.Equal(t, address, endpoint)
			require.Equal(t, row.ProviderKey(), key)
			var message []byte
			require.NoError(t, json.Unmarshal(payload, &message))
			require.Contains(t, string(message), "Subject: Invitation to join Delivery space")
			return nil
		}}
	require.NoError(t, transport.send(ctx, row))
	_, err = pool.Exec(ctx, `DELETE FROM profile WHERE entity_id=$1`, inviter)
	require.NoError(t, err)
	require.ErrorIs(t, transport.send(ctx, row), domain.ErrNotFound)
	_, err = pool.Exec(ctx, `UPDATE membership_request SET expires_at=now()-interval '1 second' WHERE id=$1`, request)
	require.NoError(t, err)
	require.ErrorIs(t, transport.send(ctx, row), domain.ErrNotFound)
	broken, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, transport.send(broken, row), context.Canceled)
	require.Equal(t, 1, sent)
	transport.supportEmail = providers.SupportEmail
	transport.mail = func(_ context.Context, endpoint, key string, _ json.RawMessage, payload json.RawMessage) error {
		require.Equal(t, providers.SupportEmail, endpoint)
		require.Contains(t, key, kind.PlatformSupportDestination)
		require.JSONEq(t, `"Organization application"`, string(payload))
		sent++
		return nil
	}
	require.NoError(t, transport.send(ctx, app.NotificationDelivery{
		OutboxID: id, Channel: "email", Purpose: "organization_associate_application",
		DestinationKey: kind.PlatformSupportDestination, Payload: json.RawMessage(`"Organization application"`),
	}))
	require.Equal(t, 2, sent)
}

func TestNotificationDeliveryWorkerPreservesAttemptsAndClearsFinalCopies(t *testing.T) {
	t.Parallel()
	ctx, pool, store, recipient := notificationWorkerFixture(t, config.DefaultCorePolicy())
	var fact int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload)
VALUES ('fixture.notification.v1',$1,'{}') RETURNING id`, recipient).Scan(&fact))
	_, err := pool.Exec(ctx, `INSERT INTO notification_delivery
(outbox_id,purpose,recipient_id,destination_selector,channel,destination,payload,attempts,created_at,updated_at)
VALUES ($1,'recover',$2,'actor','email','{"address":"fixture@example.test"}','{}',1,now()-interval '20 minutes',now()-interval '11 minutes'),
       ($1,'expire',$2,'actor','email','{}','{}',0,now()-interval '25 hours',now()),
       ($1,'refuse',$2,'actor','email','{}','{}',4,now(),now()-interval '1 minute'),
       ($1,'retry',$2,'actor','email','{}','{}',0,now(),now())`, fact, recipient)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE notification_delivery SET outcome='provider_failed' WHERE purpose='refuse'`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO notification_delivery
(outbox_id,purpose,recipient_id,destination_selector,channel,destination,payload)
VALUES ($1,'missing_source',$2,'actor','email','{}','{}')`, fact+1, recipient)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE entity_type_config SET options=jsonb_set(options,'{notifications,delivery_max_age_seconds}','30')
WHERE entity_type='platform'`)
	require.NoError(t, err)
	require.NoError(t, store.RecoverNotificationDeliveries(ctx, fixtureDeliveryPolicy.MaxAgeSeconds))

	var keys []string
	var sending sync.Mutex // the drain sends each delivery on its own
	worker := app.NotificationDeliveryWorker{
		Store: store, Policy: fixtureDeliveryPolicy,
		Send: func(_ context.Context, delivery app.NotificationDelivery) error {
			sending.Lock()
			defer sending.Unlock()
			var persisted int16
			assert.NoError(t, pool.QueryRow(ctx, `SELECT attempts FROM notification_delivery WHERE outbox_id=$1 AND purpose=$2`, fact, delivery.Purpose).Scan(&persisted))
			assert.Equal(t, delivery.Attempts, persisted)
			switch delivery.Purpose {
			case "refuse":
				return errors.New("provider refusal")
			case "retry":
				if delivery.Attempts == 1 {
					return errors.New("temporary provider refusal")
				}
				return nil
			}
			keys = append(keys, delivery.ProviderKey())
			if len(keys) == 1 {
				return app.ErrNotificationSendUnknown
			}
			return nil
		},
	}
	require.NoError(t, worker.Drain(ctx))
	require.Len(t, keys, 2)
	require.Equal(t, keys[0], keys[1])
	assertNotificationDeliveryState(t, ctx, pool, "recover", "sent", "", 3)
	assertNotificationDeliveryState(t, ctx, pool, "expire", "dead_letter", "expired", 0)
	assertNotificationDeliveryState(t, ctx, pool, "refuse", "dead_letter", "exhausted", 5)
	assertNotificationDeliveryState(t, ctx, pool, "retry", "sent", "", 2)
	assertNotificationDeliveryState(t, ctx, pool, "missing_source", "suppressed", "source_or_actor_erased", 0)
}

func TestNotificationWorkerRequiresDurableAttemptBeforeSending(t *testing.T) {
	t.Parallel()
	ctx, pool, store, _ := notificationWorkerFixture(t, config.DefaultCorePolicy())
	_, err := pool.Exec(ctx, "ALTER TABLE notification_delivery RENAME TO unavailable_delivery_store")
	require.NoError(t, err)
	worker := app.NotificationDeliveryWorker{Store: store, Policy: fixtureDeliveryPolicy, Send: func(context.Context, app.NotificationDelivery) error {
		t.Fatal("provider called without a durable attempt")
		return nil
	}}
	require.Error(t, worker.Drain(ctx))
}

func TestNotificationDrainContinuesThroughBacklog(t *testing.T) {
	t.Parallel()
	ctx, pool, store, recipient := notificationWorkerFixture(t, config.DefaultCorePolicy())
	_, err := pool.Exec(ctx, `WITH source AS (
 INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('fixture.notification.v1',$1,'{}') RETURNING id
)
INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel)
SELECT source.id,'burst_'||i,$1,'actor','email' FROM source CROSS JOIN generate_series(1,101) i`, recipient)
	require.NoError(t, err)

	var sends atomic.Int32
	worker := app.NotificationDeliveryWorker{Store: store, Policy: fixtureDeliveryPolicy, Send: func(context.Context, app.NotificationDelivery) error {
		sends.Add(1)
		return nil
	}}
	require.NoError(t, worker.Drain(ctx))
	require.Equal(t, int32(101), sends.Load())
}

// One recipient's slow provider or push gateway delays no other delivery (seed 2026-12-29, #450): each claimed push is
// sent on its own, and while a push hangs the drain still claims the deliveries that arrive meanwhile. E-mail goes one
// at a time (seed 2026-12-29: our own relay is no stalling third party).
func TestNotificationDrainSendsEachDeliveryOnItsOwn(t *testing.T) {
	t.Parallel()
	ctx, pool, store, recipient := notificationWorkerFixture(t, config.DefaultCorePolicy())
	insert := func(channel string, purposes ...string) {
		t.Helper()
		_, err := pool.Exec(ctx, `WITH source AS (
 INSERT INTO outbox(kind,aggregate_id,payload) VALUES ('fixture.notification.v1',$1,'{}') RETURNING id
)
INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel)
SELECT source.id,purpose,$1,'actor',$3 FROM source CROSS JOIN unnest($2::text[]) purpose`, recipient, purposes, channel)
		require.NoError(t, err)
	}
	insert("push", "a_stalled", "b_other") // the stalled delivery is claimed first
	release, releaseMail, sent := make(chan struct{}), make(chan struct{}), make(chan string, 4)
	worker := app.NotificationDeliveryWorker{Store: store, Policy: fixtureDeliveryPolicy, Poll: 10 * time.Millisecond,
		Send: func(_ context.Context, delivery app.NotificationDelivery) error {
			switch delivery.Purpose {
			case "a_stalled":
				<-release
			case "d_mail_held":
				<-releaseMail
			}
			sent <- delivery.Purpose
			return nil
		}}
	drained := make(chan error, 1)
	go func() { drained <- worker.Drain(ctx) }()
	receive := func() string {
		t.Helper()
		select {
		case purpose := <-sent:
			return purpose
		case <-time.After(30 * time.Second):
			t.Fatal("a delivery waited on the stalled send")
			return ""
		}
	}
	require.Equal(t, "b_other", receive(), "the other delivery goes while the first hangs")
	require.Eventually(t, func() bool {
		var state string
		return pool.QueryRow(ctx, `SELECT state FROM notification_delivery WHERE purpose='b_other'`).Scan(&state) == nil && state == "sent"
	}, 30*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond) // the drain has read the queue again and waits on the hanging send
	insert("push", "c_later")
	require.Equal(t, "c_later", receive(), "a delivery arriving while the send hangs goes too")
	close(release)
	require.Equal(t, "a_stalled", receive())
	require.NoError(t, <-drained)
	assertNotificationDeliveryState(t, ctx, pool, "a_stalled", "sent", "", 1)
	assertNotificationDeliveryState(t, ctx, pool, "c_later", "sent", "", 1)

	insert("email", "d_mail_held", "e_mail_next")
	go func() { drained <- worker.Drain(ctx) }()
	select {
	case purpose := <-sent:
		t.Fatalf("%s went while an e-mail send hung", purpose)
	case <-time.After(300 * time.Millisecond):
	}
	close(releaseMail)
	require.Equal(t, "d_mail_held", receive())
	require.Equal(t, "e_mail_next", receive(), "the next e-mail goes once the first is done")
	require.NoError(t, <-drained)
}

func assertNotificationDeliveryState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, purpose, state, outcome string, attempts int16) {
	t.Helper()
	var gotState, gotOutcome string
	var gotAttempts int16
	var scrubbed bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT state,COALESCE(outcome,''),attempts,destination IS NULL AND payload IS NULL
FROM notification_delivery WHERE purpose=$1`, purpose).Scan(&gotState, &gotOutcome, &gotAttempts, &scrubbed))
	require.Equal(t, state, gotState)
	require.Equal(t, outcome, gotOutcome)
	require.Equal(t, attempts, gotAttempts)
	require.True(t, scrubbed)
}

func TestNotificationRuntimeRetention(t *testing.T) {
	t.Parallel()
	deployment := config.DefaultCorePolicy()
	deployment.Inbox = config.Inbox{Days: 2, Cap: 5}
	ctx, pool, store, recipient := notificationWorkerFixture(t, deployment)
	t.Run("PartitionFailurePreventsServing", func(t *testing.T) {
		disconnected, err := pgxpool.NewWithConfig(t.Context(), pool.Config())
		require.NoError(t, err)
		disconnected.Close()
		store := postgres.NewStore(pgscope.New(disconnected), config.DefaultCorePolicy())
		err = withNotificationRuntime(ctx, store, nil, time.Hour, zap.NewNop(), func(context.Context) error {
			return errors.New("served without notification partitions")
		})
		require.ErrorContains(t, err, "closed pool")
	})
	var other uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Another','User','Another User')->>'user_id')::uuid`,
		uuid.NewString()+"@example.test").Scan(&other))
	_, err := pool.Exec(ctx, `INSERT INTO notification(id,type_id,recipient_id,outbox_id,created_at)
SELECT uuidv7(),t.id,$1::uuid,i,now()-make_interval(mins=>i) FROM generate_series(1,101) i,
attribute_type t WHERE t.namespace='core' AND t.name='mention' AND t.kind='notification'
UNION ALL
SELECT uuidv7(),t.id,$2::uuid,1000,now()-interval '3 days' FROM attribute_type t
WHERE t.namespace='core' AND t.name='mention' AND t.kind='notification'`, recipient, other)
	require.NoError(t, err)
	for id, expected := range map[uuid.UUID]int{recipient: 5, other: 0} {
		user := app.WithActor(ctx, app.ActorContext{Requester: id, Effective: id})
		rows, err := store.Notifications().NotificationInbox(user, id, app.NotificationInboxQuery{})
		require.NoError(t, err)
		require.Len(t, rows, expected)
	}
	_, err = pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at)
SELECT $1,t.id,'fixture-'||d.status||'-'||d.age,d.status,now()-make_interval(days=>d.age)
FROM attribute_type t, (VALUES ('active',31),('active',1),('expired',1),('disabled',31)) d(status,age)
WHERE t.namespace='push' AND t.name='transport.webpush'`, recipient)
	require.NoError(t, err)
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	var fact int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload,created_at)
VALUES ('fixture.notification.v1',$1,'{}',now()-interval '30 days') RETURNING id`, recipient).Scan(&fact))
	// A final delivery goes by its own age, past the seven-day event lifetime, though its outbox row is still there.
	_, err = pool.Exec(ctx, `INSERT INTO notification_delivery
(outbox_id,purpose,recipient_id,destination_selector,channel,state,attempts,created_at,updated_at,outcome)
VALUES ($2,'retained',$1,'actor','email','sent',1,now()-interval '6 days',now()-interval '6 days',NULL),
       ($2,'retired',$1,'actor','email','sent',1,now()-interval '8 days',now()-interval '8 days',NULL),
       ($2,'expired',$1,'actor','email','dead_letter',0,now()-interval '9 days',now()-interval '8 days','expired')`, recipient, fact)
	require.NoError(t, err)
	require.NoError(t, withNotificationRuntime(ctx, store, nil, time.Hour, zap.NewNop(), func(ctx context.Context) error {
		require.EventuallyWithT(t, func(check *assert.CollectT) {
			var inbox int
			var devices, deliveries []string
			var source bool
			assert.NoError(check, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM notification),
  ARRAY(SELECT endpoint FROM push_subscription ORDER BY endpoint),
  ARRAY(SELECT purpose FROM notification_delivery ORDER BY purpose),
  EXISTS(SELECT FROM outbox WHERE id=$1 AND NOT notification_intake_complete)`, fact).Scan(&inbox, &devices, &deliveries, &source))
			// The sweep removes rows past the inbox age; intake keeps the cap (#413), and these rows bypassed intake.
			assert.Equal(check, 101, inbox)
			assert.Equal(check, []string{"fixture-active-1", "fixture-disabled-31"}, devices)
			assert.Equal(check, []string{"retained"}, deliveries)
			assert.True(check, source)
		}, 2*time.Second, 20*time.Millisecond)
		return nil
	}))
}

func TestViewerPageStatusMatchesStandaloneOverHTTP(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	const fields = `unread { notifications byCategory { count category } }
	  pendingInvitations { id language }
	  pendingApplications { id }
	  secondFactorRequirement { covered satisfied deadline secondWayNeeded }`
	call := func(ctx context.Context, query string) json.RawMessage {
		t.Helper()
		payload, err := json.Marshal(map[string]string{"query": query})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		reply := httptest.NewRecorder()
		f.served.ServeHTTP(reply, request)
		require.Equal(t, http.StatusOK, reply.Code)
		var data struct {
			Data   struct{ Viewer json.RawMessage }
			Errors []json.RawMessage
		}
		require.NoError(t, json.Unmarshal(reply.Body.Bytes(), &data))
		require.Empty(t, data.Errors)
		return data.Data.Viewer
	}
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.member, Effective: f.member,
		Authentication: app.SessionInfo{Authenticated: true, AuthMethods: []string{"pwd"}}})
	grouped := call(ctx, "{viewer{pageStatus{"+fields+"}}}")
	var got struct{ PageStatus json.RawMessage }
	require.NoError(t, json.Unmarshal(grouped, &got))
	require.JSONEq(t, string(call(ctx, "{viewer{"+fields+"}}")), string(got.PageStatus))
	anonymous := app.WithActor(t.Context(), app.ActorContext{Anonymous: true})
	require.JSONEq(t, `{"pageStatus":null}`, string(call(anonymous, "{viewer{pageStatus{"+fields+"}}}")))
}

// testSenders are fixed send functions as the transports' senders.
func testSenders(sends map[string]any) map[string]pushSender {
	senders := make(map[string]pushSender, len(sends))
	for adapter, send := range sends {
		senders[adapter] = fixedSender(send)
	}
	return senders
}

// fixedSender is a send function as a transport's sender, over no client of its own; nil is no sender. A sender of
// Web Push's form gets the stored payload, a native or gateway sender the decoded message.
func fixedSender(send any) pushSender {
	switch send := send.(type) {
	case app.NotificationSender:
		return rawSender(send)
	case func(context.Context, string, string, json.RawMessage, json.RawMessage) error:
		return rawSender(send)
	case func(context.Context, string, string, json.RawMessage, app.PushMessage) error:
		if send != nil {
			return pushSender{http.DefaultClient, func(*http.Client) pushSend { return native(send) }}
		}
	}
	return pushSender{}
}

func rawSender(send app.NotificationSender) pushSender {
	if send == nil {
		return pushSender{}
	}
	return pushSender{http.DefaultClient, func(*http.Client) pushSend {
		return func(ctx context.Context, endpoint, key string, keys json.RawMessage, _ app.PushMessage, stored json.RawMessage) error {
			return send(ctx, endpoint, key, keys, stored)
		}
	}}
}
