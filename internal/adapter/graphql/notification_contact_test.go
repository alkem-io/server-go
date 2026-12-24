package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

func TestContactNotificationOverHTTP(t *testing.T) {
	t.Parallel()
	const source = "contact.message.v1"
	f := newInviteFixture(t)
	svc := &app.Services{
		ContactMessage: &app.ContactMessageService{Tx: f.store, Acting: f.store},
		Settings:       &app.SettingsService{Tx: f.store},
		Boot:           &app.BootService{Reader: &app.SubtreeService{Repository: f.store}, Repository: f.store, Domain: "platform.test"},
		Viewer:         &app.ViewerService{Reader: f.store, Accounts: f.store},
		Notifications:  &app.NotificationService{Repo: f.store.Notifications()},
	}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: svc}, Directives: resolver.Directives(),
	}), false, false)
	core, err := f.store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core}), 30*time.Second)
	defer cancel()
	// The code-only branch uses the three purpose bindings in this isolated registry.
	// When Seed's activation is present this statement matches no rows.
	_, err = f.pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options, '{source_kinds}', jsonb_build_array($1::text))
		WHERE kind='notification' AND name IN ('message_received','organization_message','organization_message_sender')
		  AND NOT COALESCE(options->'source_kinds' ? $1::text, false)`, source)
	require.NoError(t, err)
	channels, err := f.store.NotificationChannels(ctx, []string{source})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"email": true, "inapp": true, "push": true}, channels)
	sender, _ := inviteUser(t, f.pool, "Contact sender")
	recipient, _ := inviteUser(t, f.pool, "Contact recipient")
	admin, _ := inviteUser(t, f.pool, "Second contact admin")
	stranger, _ := inviteUser(t, f.pool, "Unrelated contact user")
	org := inviteOrganization(t, f.pool, sender, "Contact org")
	_, creation, _ := coreCreation(t, f.pool)
	require.NoError(t, creation.AssignRole(ctx, core, admin, org, "associate"))
	require.NoError(t, creation.AssignRole(ctx, core, admin, org, "admin"))
	owner, _ := inviteUser(t, f.pool, "Contact owner")
	ownerAdmin, _ := inviteUser(t, f.pool, "Contact owner and admin")
	associate, _ := inviteUser(t, f.pool, "Contact associate")
	for actor, roles := range map[uuid.UUID][]credential.Role{owner: {"associate", "owner"},
		ownerAdmin: {"associate", "owner", "admin"}, associate: {"associate"}} {
		for _, role := range roles {
			require.NoError(t, creation.AssignRole(ctx, core, actor, org, role))
		}
	}
	_, err = f.pool.Exec(ctx, `SELECT setval(pg_get_serial_sequence('outbox','id'), ('x'||substr(md5($1),1,12))::bit(48)::bigint * 1000 + 1, false)`, sender.String())
	require.NoError(t, err)
	logCore, logs := observer.New(zap.InfoLevel)
	worker := &app.NotificationConsumer{Apply: f.store.MaterializeNotification, Actor: core, Logger: zap.New(logCore), Origin: issuedOrigin}
	intake := issuedNotificationIntake(t, ctx, worker, f.store, source)
	send := func(from, to uuid.UUID, onBehalfOf *uuid.UUID, text string) (app.OutboxMessage, contactFact) {
		t.Helper()
		answer := f.do(t, from, contactMutation, map[string]any{"actor": to, "message": text, "onBehalfOf": onBehalfOf})
		require.Empty(t, answer.Errors)
		require.JSONEq(t, `{"sendContactMessage":true}`, string(answer.Data))
		event := app.OutboxMessage{Kind: source, AggregateID: to}
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT id,payload,created_at FROM outbox
			WHERE kind=$1 AND aggregate_id=$2 ORDER BY id DESC LIMIT 1`, source, to).
			Scan(&event.ID, &event.Payload, &event.CreatedAt))
		var fact contactFact
		require.NoError(t, json.Unmarshal(event.Payload, &fact))
		require.Nil(t, fact.Body)
		return event, fact
	}
	inbox := func(actor uuid.UUID) string {
		t.Helper()
		answer := f.do(t, actor, "{notifications{edges{node{id type payload}}} viewer{unread{notifications}}}", nil)
		require.Empty(t, answer.Errors)
		return string(answer.Data)
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var total int
		require.NoError(t, f.pool.QueryRow(ctx, query, args...).Scan(&total))
		return total
	}
	email := func(event app.OutboxMessage, to uuid.UUID, purpose string) *mail.Message {
		t.Helper()
		var raw, content []byte
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload FROM notification_delivery
			WHERE outbox_id=$1 AND recipient_id=$2 AND purpose=$3 AND channel='email'`, event.ID, to, purpose).Scan(&raw))
		require.NoError(t, json.Unmarshal(raw, &content))
		message, err := mail.ReadMessage(bytes.NewReader(content))
		require.NoError(t, err)
		return message
	}

	consent := f.do(t, recipient, `mutation($id:UUID!){setSettings(id:$id,namespace:"core",name:"email_contact",value:true){id}}`,
		map[string]any{"id": recipient})
	require.Empty(t, consent.Errors)
	direct, directFact := send(sender, recipient, nil, "Direct contact body")
	intake(direct)
	require.NoError(t, worker.Handle(ctx, direct))
	require.Equal(t, 1, count(`SELECT count(*) FROM notification WHERE outbox_id=$1 AND recipient_id=$2
		AND NOT (payload ? 'message')`, direct.ID, recipient))
	require.Contains(t, inbox(recipient), "Direct contact body")
	require.NotContains(t, inbox(stranger), "Direct contact body")
	require.NotContains(t, inbox(sender), "Direct contact body")
	message := email(direct, recipient, "message_received")
	require.Equal(t, "Contact sender sent you a message!", message.Header.Get("Subject"))
	require.NotEmpty(t, message.Header.Get("Reply-To"))
	directBody, err := io.ReadAll(quotedprintable.NewReader(message.Body))
	require.NoError(t, err)
	require.Contains(t, string(directBody), "You can reply to this email")

	organization, _ := send(sender, org, nil, "Organization contact body")
	intake(organization)
	require.Equal(t, 1, count(`SELECT count(*) FROM notification_delivery
		WHERE outbox_id=$1 AND recipient_id=$2 AND channel='push'`, organization.ID, sender))
	require.Equal(t, "You have sent a message to Contact org!", email(organization, sender, "organization_message_sender").Header.Get("Subject"))
	require.Equal(t, "", email(organization, sender, "organization_message_sender").Header.Get("Reply-To"))
	require.Equal(t, "Contact sender sent a message to your organization", email(organization, admin, "organization_message").Header.Get("Subject"))
	require.Contains(t, inbox(admin), "Organization contact body")
	// Every admin and owner is told, once each; a plain associate is not (#394).
	for _, recipient := range []uuid.UUID{owner, ownerAdmin} {
		require.Equal(t, 1, count(`SELECT count(*) FROM notification_delivery WHERE outbox_id=$1 AND recipient_id=$2
			AND purpose='organization_message' AND channel='email'`, organization.ID, recipient))
		require.Equal(t, 1, strings.Count(inbox(recipient), "Organization contact body"))
	}
	require.Zero(t, count(`SELECT count(*) FROM notification_delivery WHERE outbox_id=$1 AND recipient_id=$2`, organization.ID, associate))
	require.NotContains(t, inbox(associate), "Organization contact body")
	const settings = `mutation($id:UUID!,$prefs:JSON!){setSettings(id:$id,namespace:"core",name:"notification_prefs",value:$prefs){id}}`
	separate := f.do(t, sender, settings, map[string]any{"id": sender,
		"prefs": map[string]any{"organization_message_sender": map[string]bool{"email": false}}})
	require.Empty(t, separate.Errors)
	withoutConfirmation, _ := send(sender, org, nil, "Separate confirmation preference")
	intake(withoutConfirmation)
	require.Zero(t, count(`SELECT count(*) FROM notification_delivery WHERE outbox_id=$1 AND channel='email'
		AND purpose='organization_message_sender'`, withoutConfirmation.ID))
	require.NotEmpty(t, email(withoutConfirmation, sender, "organization_message").Header.Get("Reply-To"))
	emptyOrg := inviteOrganization(t, f.pool, uuid.Nil, "Zero contact admins")
	empty, _ := send(sender, emptyOrg, nil, "Zero admin body")
	intake(empty)
	require.Zero(t, count(`SELECT count(*) FROM notification_delivery WHERE outbox_id=$1 AND purpose='organization_message'`, empty.ID))

	delegated, delegatedFact := send(sender, recipient, &org, "Delegated contact body")
	require.Equal(t, org, delegatedFact.SenderID)
	require.Equal(t, sender, delegatedFact.Attribution["initiator"])
	intake(delegated)
	delegatedMail := email(delegated, recipient, "message_received")
	require.Equal(t, "Contact org sent you a message!", delegatedMail.Header.Get("Subject"))
	require.Empty(t, delegatedMail.Header.Get("Reply-To"))
	delegatedBody, err := io.ReadAll(quotedprintable.NewReader(delegatedMail.Body))
	require.NoError(t, err)
	require.Contains(t, string(delegatedBody), "Delegated contact body")
	require.NotContains(t, string(delegatedBody), "You can reply to this email")

	missing, missingFact := send(sender, recipient, nil, "Removed source body")
	_, err = f.pool.Exec(ctx, `DELETE FROM message WHERE id=$1`, missingFact.MessageID)
	require.NoError(t, err)
	intake(missing)
	require.Zero(t, count(`SELECT count(*) FROM notification_delivery WHERE outbox_id=$1`, missing.ID))
	suppressed := logs.FilterMessage("notification intake suppressed").All()
	require.Len(t, suppressed, 1)
	require.Equal(t, "sender_erased", suppressed[0].ContextMap()["outcome"])

	require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by)
			VALUES($1,'user','scrub',now(),$2)`, sender, core); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE entity SET entity_type='parked_actor',handle='erased-'||id::text WHERE id=$1`, sender)
		return err
	}))
	require.NotContains(t, inbox(recipient), "Direct contact body")
	require.Contains(t, inbox(recipient), "Delegated contact body")
	answer := f.do(t, recipient, `mutation {markNotifications(state:READ){unread{notifications}}}`, nil)
	require.Empty(t, answer.Errors)
	require.JSONEq(t, `{"markNotifications":{"unread":{"notifications":0}}}`, string(answer.Data))
	require.Equal(t, 1, count(`SELECT count(*) FROM notification WHERE outbox_id=$1
		AND state='unread' AND payload#>>'{refs,messages,0}'=$2`, direct.ID, directFact.MessageID.String()))

	policy := app.NotificationDeliveryPolicy{Attempts: 5, MaxAgeSeconds: 86400}
	for range 2 {
		delivery, err := f.store.ClaimNotificationDelivery(ctx, policy)
		require.NoError(t, err)
		require.Equal(t, direct.ID, delivery.OutboxID)
		require.Equal(t, "suppressed", delivery.State)
	}
	require.Equal(t, 2, count(`SELECT count(*) FROM notification_delivery
		WHERE outbox_id=$1 AND outcome='sender_erased' AND destination IS NULL AND payload IS NULL`, direct.ID))
}
