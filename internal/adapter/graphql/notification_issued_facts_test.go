package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/quotedprintable"
	"net/mail"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

const issuedOrigin = "https://alkemio.example.test"

type issuedIdentityProvider struct {
	identity.Provider
	observed *identity.Identity
}

func (p issuedIdentityProvider) Identity(context.Context, uuid.UUID) (*identity.Identity, error) {
	return p.observed, nil
}

func TestIssuedNotificationFacts(t *testing.T) {
	t.Parallel()
	t.Run("Identity", testIssuedIdentityNotifications)
	t.Run("TopLevelSpace", testIssuedSpaceNotification)
}

func testIssuedIdentityNotifications(t *testing.T) {
	const registered, verified, password = "identity.registered.v1", "identity.email_verified.v1", "identity.password_changed.v1"
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	source := pgscope.New(pool)
	store := postgres.NewStore(source, deploymentconfig.DefaultCorePolicy())
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	ctx = app.WithServiceCaller(app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core}))
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	admin, _ := inviteUser(t, pool, "Registration Admin")
	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, admin)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)
	// A password sign-up becomes a user when its address is verified (#363): its registration and its verification are facts
	// of the same provisioning.
	observed := identity.Identity{ID: uuid.New(), Email: uuid.NewString() + "@example.test", State: "active", EmailVerified: true,
		FirstName: "New", LastName: "Registrant", Terms: new(true), UpdatedAt: now, PasswordCredentialUpdatedAt: &now}
	_, err = pool.Exec(ctx, `SELECT setval(pg_get_serial_sequence('outbox','id'), ('x'||substr(md5($1),1,12))::bit(48)::bigint * 1000 + 1, false)`, observed.ID.String())
	require.NoError(t, err)
	provision := app.IdentityProvisioner{Repository: store, Provider: issuedIdentityProvider{observed: &observed}, Timeout: 5 * time.Second, CoreServiceActor: core}
	require.NoError(t, provision.Provision(ctx, observed.ID))
	var actor uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT actor_id FROM identity_binding WHERE provider='kratos' AND external_id=($1::uuid)::text`, observed.ID).Scan(&actor))
	project := func() {
		t.Helper()
		require.NoError(t, store.WithIdentityCaptureWrite(ctx, observed.ID, func(ctx context.Context, tx app.IdentityCaptureTx) error {
			return tx.ProjectIdentity(ctx, func(context.Context) (*identity.Identity, error) { return &observed, nil }, &app.IdentityCaptureHint{})
		}))
	}
	changed := now.Add(time.Second)
	observed.UpdatedAt, observed.PasswordCredentialUpdatedAt = changed, &changed
	project()
	observed.Email, observed.UpdatedAt = uuid.NewString()+"@example.test", changed.Add(time.Second)
	project()

	consumer := &app.NotificationConsumer{Apply: store.MaterializeNotification, Actor: core, Logger: zap.NewNop(), Origin: issuedOrigin}
	intake := issuedNotificationIntake(t, ctx, consumer, store, registered, verified, password)
	rows, err := pool.Query(ctx, `SELECT id,kind,payload,created_at FROM outbox WHERE aggregate_id=$1 ORDER BY id`, actor)
	require.NoError(t, err)
	defer rows.Close()
	var facts []app.OutboxMessage
	for rows.Next() {
		event := app.OutboxMessage{AggregateID: actor}
		require.NoError(t, rows.Scan(&event.ID, &event.Kind, &event.Payload, &event.CreatedAt))
		facts = append(facts, event)
	}
	require.NoError(t, rows.Err())
	require.Len(t, facts, 4)
	for _, fact := range facts {
		intake(fact)
		require.NoError(t, consumer.Handle(ctx, fact))
	}
	var inbox, push, late int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification WHERE recipient_id=$1 AND outbox_id=$2`, actor, facts[1].ID).Scan(&inbox))
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1 AND channel='push'`, facts[1].ID).Scan(&push))
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1`, facts[3].ID).Scan(&late))
	require.Equal(t, []int{1, 1, 0}, []int{inbox, push, late})

	email := func(id int64, recipient uuid.UUID) (string, string) {
		t.Helper()
		var raw json.RawMessage
		require.NoError(t, pool.QueryRow(ctx, `SELECT payload FROM notification_delivery WHERE outbox_id=$1 AND recipient_id=$2 AND channel='email'`, id, recipient).Scan(&raw))
		return issuedEmailText(t, raw)
	}
	subject, body := email(facts[0].ID, admin)
	require.Equal(t, "New user registration on Alkemio: New Registrant", subject)
	require.Contains(t, body, observed.Email)
	profileURL := func(id uuid.UUID) string {
		t.Helper()
		var handle string
		require.NoError(t, pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, id).Scan(&handle))
		return "/user/" + handle
	}
	require.Contains(t, body, issuedOrigin+profileURL(actor)+`"`)
	require.Contains(t, body, issuedOrigin+profileURL(admin)+"/settings/notifications")
	subject, body = email(facts[1].ID, actor)
	require.Equal(t, "Alkemio - Registration successful!", subject)
	require.Contains(t, body, "Dear New")
	subject, body = email(facts[2].ID, actor)
	require.Equal(t, "Security alert: your Alkemio password was changed", subject)
	require.Contains(t, body, changed.Format("02/01/2006, 15:04:05 UTC"))
	observed.EmailVerified = false
	project()
	observed.EmailVerified, observed.UpdatedAt = true, changed.Add(2*time.Second)
	project()
	stale := app.OutboxMessage{Kind: verified, AggregateID: actor}
	require.NoError(t, pool.QueryRow(ctx, `UPDATE outbox SET created_at=now()-interval '25 hours'
WHERE id=(SELECT max(id) FROM outbox WHERE kind=$1 AND aggregate_id=$2)
RETURNING id,payload,created_at`, verified, actor).Scan(&stale.ID, &stale.Payload, &stale.CreatedAt))
	intake(stale)
	var complete bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT notification_intake_complete
AND NOT EXISTS (SELECT FROM notification_delivery WHERE outbox_id=$1) FROM outbox WHERE id=$1`, stale.ID).Scan(&complete))
	require.True(t, complete)
}

func testIssuedSpaceNotification(t *testing.T) {
	const source = "space.created.v1"
	f := newCreateSpaceFixture(t)
	store := postgres.NewStore(pgscope.New(f.pool), deploymentconfig.DefaultCorePolicy())
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry) // intake resolves a source's purposes from the declarations loaded at startup
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	ctx = app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
		VALUES($1,platform_id(),'support'),($2,platform_id(),'license-manager'),($3,platform_id(),'support'),
		      ($4,platform_id(),'spaces-reader')`, f.eco1Admin, f.outsider, f.admin, f.member)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `SELECT setval(pg_get_serial_sequence('outbox','id'), ('x'||substr(md5($1),1,12))::bit(48)::bigint * 1000 + 1, false)`, f.account.String())
	require.NoError(t, err)
	top := f.create(t, f.admin, map[string]any{"account": f.account.String(), "blueprint": blueprint("New notice space", nil)})
	require.Empty(t, top.Errors)
	require.NotNil(t, top.Data.CreateSpace)
	node := top.Data.CreateSpace.Node.ID
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity_fact
WHERE entity_id=$1 AND fact_id='parent_rights_policy' AND (value).string_value='closed'`, node))
	var event = app.OutboxMessage{Kind: source, AggregateID: node}
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id,payload,created_at FROM outbox WHERE kind=$1 AND aggregate_id=$2`, source, node).
		Scan(&event.ID, &event.Payload, &event.CreatedAt))
	_, err = f.pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
SELECT u.id,t.id,u.id<>$2,true,u.id IN ($1,$2) FROM unnest(ARRAY[$1::uuid,$2::uuid,$3::uuid,$4::uuid]) u(id)
CROSS JOIN attribute_type t WHERE t.namespace='core' AND t.name='platform_admin_space_created'`, f.eco1Admin, f.admin, f.outsider, f.member)
	require.NoError(t, err)
	logCore, logs := observer.New(zap.InfoLevel)
	consumer := &app.NotificationConsumer{Apply: store.MaterializeNotification, Actor: core, Logger: zap.New(logCore), Origin: issuedOrigin}
	issuedNotificationIntake(t, ctx, consumer, store, source)(event)
	var payload json.RawMessage
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload FROM notification_delivery WHERE outbox_id=$1 AND recipient_id=$2 AND channel='email'`, event.ID, f.eco1Admin).Scan(&payload))
	subject, body := issuedEmailText(t, payload)
	require.Equal(t, "New space created - New notice space", subject)
	page, err := store.ReadSubtreePage(ctx, app.SubtreeQuery{IDs: []uuid.UUID{node}, Selection: app.SpaceSelection{Fields: []string{"url"}, Parents: true}}, nil, nil, 1)
	require.NoError(t, err)
	headers := page.Headers
	path := headers[node].URL(headers)
	require.NotNil(t, path)
	require.Contains(t, body, issuedOrigin+*path+`"`)
	require.Contains(t, body, "created a new space")
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM notification WHERE outbox_id=$1 AND recipient_id=$2`, event.ID, f.eco1Admin))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1 AND recipient_id=$2 AND channel='push'`, event.ID, f.eco1Admin))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1 AND recipient_id=$2 AND channel='email'`, event.ID, f.admin))
	require.Zero(t, f.count(t, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1 AND recipient_id=$2 AND channel='push'`, event.ID, f.admin))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1 AND recipient_id=$2 AND channel='email'`, event.ID, f.outsider))
	require.Zero(t, f.count(t, `SELECT (SELECT count(*) FROM notification WHERE outbox_id=$1 AND recipient_id=$2) +
 (SELECT count(*) FROM notification_delivery WHERE outbox_id=$1 AND recipient_id=$2)`, event.ID, f.member))
	inbox := app.NotificationService{Repo: store.Notifications()}
	for _, recipient := range []uuid.UUID{f.eco1Admin, f.outsider} {
		viewer := app.WithActor(ctx, app.ActorContext{Requester: recipient, Effective: recipient})
		page, err := inbox.Notifications(viewer, 10, nil, app.NotificationInboxQuery{Payload: true}, app.SpaceSelection{})
		require.NoError(t, err)
		require.Len(t, page.Rows, 1)
		require.Equal(t, "platform_admin_space_created", page.Rows[0].Type)
		require.Contains(t, string(page.Rows[0].Payload), node.String())
	}
	child := f.create(t, f.member, map[string]any{"parent": f.eco1.String(), "blueprint": blueprint("Subspace notice fixture", nil)})
	require.Empty(t, child.Errors)
	require.NotNil(t, child.Data.CreateSpace)
	require.Zero(t, f.count(t, `SELECT count(*) FROM outbox WHERE kind=$1 AND aggregate_id=$2`, source, child.Data.CreateSpace.Node.ID))

	second := f.create(t, f.admin, map[string]any{"account": f.account.String(), "blueprint": blueprint("Notice after erasure", nil)})
	require.Empty(t, second.Errors)
	require.NotNil(t, second.Data.CreateSpace)
	secondEvent := app.OutboxMessage{Kind: source, AggregateID: second.Data.CreateSpace.Node.ID}
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM outbox WHERE kind=$1 AND aggregate_id=$2`, source, secondEvent.AggregateID).Scan(&secondEvent.ID))
	_, err = f.pool.Exec(ctx, `ALTER TABLE profile RENAME TO notification_profile_unavailable`)
	require.NoError(t, err)
	require.Error(t, consumer.Handle(ctx, secondEvent))
	_, err = f.pool.Exec(ctx, `ALTER TABLE notification_profile_unavailable RENAME TO profile`)
	require.NoError(t, err)
	require.Zero(t, f.count(t, `SELECT count(*) FROM outbox WHERE id=$1 AND notification_intake_complete`, secondEvent.ID))
	_, err = f.pool.Exec(ctx, `DELETE FROM profile WHERE entity_id=$1`, f.admin)
	require.NoError(t, err)
	require.NoError(t, consumer.Handle(ctx, secondEvent))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM outbox WHERE id=$1 AND notification_intake_complete`, secondEvent.ID))
	require.Zero(t, f.count(t, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1`, secondEvent.ID))
	suppressions := logs.FilterMessage("notification intake suppressed").All()
	require.Len(t, suppressions, 1)
	require.Equal(t, map[string]any{
		"outboxID": secondEvent.ID, "purpose": "platform_admin_space_created", "outcome": "source_or_actor_erased",
	}, suppressions[0].ContextMap())
}

func issuedEmailText(t *testing.T, raw json.RawMessage) (string, string) {
	t.Helper()
	var message []byte
	require.NoError(t, json.Unmarshal(raw, &message))
	email, err := mail.ReadMessage(bytes.NewReader(message))
	require.NoError(t, err)
	body, err := io.ReadAll(quotedprintable.NewReader(email.Body))
	require.NoError(t, err)
	return email.Header.Get("Subject"), string(body)
}
