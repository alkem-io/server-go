package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/quotedprintable"
	"net/mail"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestIssuedInvitationEmail(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	core, err := f.store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	ctx = app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
	const source = "membership.requested.v1"
	const origin = "https://alkemio.example.test"
	const purpose = "space_community_invitation_user_platform"
	_, err = f.pool.Exec(ctx, `SELECT setval(pg_get_serial_sequence('outbox','id'),
		('x'||substr(md5($1),1,12))::bit(48)::bigint * 1000 + 1, false)`, f.space.String())
	require.NoError(t, err)
	worker := app.NotificationConsumer{Apply: f.store.MaterializeNotification, Actor: core, Logger: zap.NewNop(), Origin: origin}
	publish := issuedNotificationIntake(t, ctx, &worker, f.store, source)
	intake := func(request uuid.UUID) int64 {
		t.Helper()
		event := app.OutboxMessage{Kind: source, AggregateID: f.space}
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT id,payload,created_at FROM outbox
			WHERE kind=$1 AND aggregate_id=$2 AND payload->>'request_id'=$3 ORDER BY id DESC LIMIT 1`,
			source, f.space, request.String()).Scan(&event.ID, &event.Payload, &event.CreatedAt))
		publish(event)
		return event.ID
	}
	address := uuid.NewString() + "@example.test"
	sent := f.invite(t, f.admin, map[string]any{"emails": []string{address}, "message": "Welcome invitation"})
	require.Equal(t, "SENT", sent[0].Outcome)
	request := sent[0].Request.ID
	first := intake(request)
	var messages []string
	var sending sync.Mutex // the drain sends each delivery on its own
	delivery := app.NotificationDeliveryWorker{
		Store: f.store, Policy: app.NotificationDeliveryPolicy{Attempts: 5, MaxAgeSeconds: 86400},
		Send: func(ctx context.Context, draft app.NotificationDelivery) error {
			require.Equal(t, purpose, draft.Purpose)
			require.Equal(t, "invitation", draft.DestinationKey)
			require.Nil(t, draft.Recipient)
			require.Empty(t, draft.Destination)
			require.Empty(t, draft.Payload)
			target, payload, err := kind.NotificationAttemptForKey(draft.DestinationKey)(ctx, draft.OutboxID, origin, f.store)
			if err != nil {
				return err
			}
			require.Equal(t, address, target)
			var raw []byte
			require.NoError(t, json.Unmarshal(payload, &raw))
			email, err := mail.ReadMessage(bytes.NewReader(raw))
			require.NoError(t, err)
			require.Equal(t, "Invitation to join Invite space", email.Header.Get("Subject"))
			body, err := io.ReadAll(quotedprintable.NewReader(email.Body))
			require.NoError(t, err)
			require.Contains(t, string(body), "Welcome invitation")
			require.Contains(t, string(body), origin+"/home?dialog=invitations")
			sending.Lock()
			defer sending.Unlock()
			messages = append(messages, draft.ProviderKey())
			return nil
		},
	}
	require.NoError(t, delivery.Drain(ctx))
	require.Len(t, messages, 1)
	const resend = `mutation($id:UUID!){resendInvitation(id:$id){id}}`
	require.Empty(t, f.do(t, f.admin, resend, map[string]any{"id": request}).Errors)
	second := intake(request)
	require.Greater(t, second, first)
	require.NoError(t, delivery.Drain(ctx))
	require.Len(t, messages, 2)
	require.NotEqual(t, messages[0], messages[1])

	for _, expiry := range []bool{false, true} {
		sent := f.invite(t, f.admin, map[string]any{"emails": []string{uuid.NewString() + "@example.test"}})
		request := sent[0].Request.ID
		id := intake(request)
		if expiry {
			_, err := f.pool.Exec(ctx, `UPDATE membership_request SET expires_at=now()-interval '1 second' WHERE id=$1`, request)
			require.NoError(t, err)
		} else {
			require.Empty(t, f.do(t, f.admin, respondMutation, map[string]any{"id": request, "event": "cancel"}).Errors)
		}
		require.NoError(t, delivery.Drain(ctx))
		var state, outcome string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT state,outcome FROM notification_delivery WHERE outbox_id=$1 AND purpose=$2`, id, purpose).Scan(&state, &outcome))
		require.Equal(t, []string{"suppressed", "source_or_actor_erased"}, []string{state, outcome})
	}
	require.Len(t, messages, 2)

	withdrawn := f.invite(t, f.admin, map[string]any{"emails": []string{uuid.NewString() + "@example.test"}})
	withdrawnID := withdrawn[0].Request.ID
	var requestFact int64
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM outbox WHERE kind=$1 AND payload->>'request_id'=$2`, source, withdrawnID.String()).Scan(&requestFact))
	_, err = f.pool.Exec(ctx, `ALTER TABLE membership_request RENAME TO notification_request_unavailable`)
	require.NoError(t, err)
	require.Error(t, worker.Handle(ctx, app.OutboxMessage{ID: requestFact, Kind: source}))
	_, err = f.pool.Exec(ctx, `ALTER TABLE notification_request_unavailable RENAME TO membership_request`)
	require.NoError(t, err)
	var complete bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT notification_intake_complete FROM outbox WHERE id=$1`, requestFact).Scan(&complete))
	require.False(t, complete)
	require.Empty(t, f.do(t, f.admin, respondMutation, map[string]any{"id": withdrawnID, "event": "cancel"}).Errors)
	withdrawnFact := intake(withdrawnID)
	var drafted bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM notification_delivery WHERE outbox_id=$1)`, withdrawnFact).Scan(&drafted))
	require.False(t, drafted)

	blocked := f.invite(t, f.admin, map[string]any{"emails": []string{uuid.NewString() + "@example.test"}})
	_, err = f.pool.Exec(ctx, `UPDATE message_budget_usage SET used=300 WHERE budget_id='invitation-email-resource'`)
	require.NoError(t, err)
	facts := len(f.facts(t))
	var before, after int
	const cooldown = `SELECT count(*) FROM message_budget_usage WHERE budget_id='invitation-resend-interval'`
	require.NoError(t, f.pool.QueryRow(ctx, cooldown).Scan(&before))
	require.Equal(t, "MESSAGE_BUDGET_EXCEEDED", f.do(t, f.admin, resend, map[string]any{"id": blocked[0].Request.ID}).code(t))
	require.Len(t, f.facts(t), facts)
	require.NoError(t, f.pool.QueryRow(ctx, cooldown).Scan(&after))
	require.Equal(t, before, after)
}

func TestIssuedOrganizationInvitationEmail(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	org := inviteOrganization(t, f.pool, f.admin, "Invite organization")
	ctx, pump := issuedNoticePump(t, f, requestNoticeFact)
	const address = "unregistered@example.test"
	answer := f.do(t, f.admin, inviteMutation, map[string]any{"resource": org, "input": map[string]any{
		"emails": []string{address}, "roles": []string{"associate"}, "message": "Hello <team>",
	}})
	require.Empty(t, answer.Errors)
	var result struct {
		Invite []struct{ Request struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(answer.Data, &result))
	require.Len(t, result.Invite, 1)
	request := result.Invite[0].Request.ID
	require.NotEqual(t, uuid.Nil, request)
	first := pump(requestNoticeFact, org, 0)
	const resend = `mutation($id:UUID!){resendInvitation(id:$id){id}}`
	require.Empty(t, f.do(t, f.admin, resend, map[string]any{"id": request}).Errors)
	second := pump(requestNoticeFact, org, first)
	for _, id := range []int64{first, second} {
		var purpose, destination string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT purpose,destination_selector FROM notification_delivery WHERE outbox_id=$1 AND channel='email'`, id).Scan(&purpose, &destination))
		require.Equal(t, "organization_associate_invitation_user_platform", purpose)
		target, payload, err := kind.NotificationAttemptForKey(destination)(ctx, id, issuedOrigin, f.store)
		require.NoError(t, err)
		require.Equal(t, address, target)
		subject, body := issuedEmailText(t, payload)
		require.Equal(t, "You are invited to join Invite organization on Alkemio", subject)
		for _, part := range []string{"Ada Admin", "associate", "Hello &lt;team&gt;", issuedOrigin + "/home?dialog=invitations"} {
			require.Contains(t, body, part)
		}
	}
}

func issuedNotificationIntake(t *testing.T, ctx context.Context, worker *app.NotificationConsumer, store *postgres.Store, sources ...string) func(app.OutboxMessage) {
	t.Helper()
	url := config.IntegrationNATSURL()
	require.NotEmpty(t, url)
	broker, err := natsadapter.Connect(ctx, url, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, broker.Close(cleanup))
	})
	capability := "issued_notifications_" + uuid.NewString()
	bindings := make([]kind.Binding, 0, len(sources))
	for _, source := range sources {
		bindings = append(bindings, kind.Binding{Kind: source, Capability: capability})
	}
	consumer, err := broker.Consumer(ctx, capability, bindings, worker, store, []time.Duration{time.Second})
	require.NoError(t, err)
	conn, err := natsgo.Connect(url)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	js, err := jetstream.New(conn)
	require.NoError(t, err)
	durable, err := js.Consumer(ctx, natsadapter.StreamName, capability)
	require.NoError(t, err)
	return func(event app.OutboxMessage) {
		t.Helper()
		require.NoError(t, broker.Publish(ctx, event))
		for ctx.Err() == nil {
			message, err := durable.Next(jetstream.FetchMaxWait(3 * time.Second))
			require.NoError(t, err)
			if message.Headers().Get(natsadapter.OutboxIDHeader) == strconv.FormatInt(event.ID, 10) {
				require.NoError(t, consumer.Deliver(ctx, message))
				return
			}
			// The test's durable also sees retained facts from other isolated PostgreSQL fixtures.
			require.NoError(t, message.Ack())
		}
		t.Fatal(ctx.Err())
	}
}
