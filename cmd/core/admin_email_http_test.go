package main

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/quotedprintable"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/push"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestAdminEmailChangeEmitsOneConfirmedFact(t *testing.T) {
	// Serial: starts its own service containers.
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	capture := testkit.KratosCaptureWithMail(t)
	const previous, replacement = "email-before@example.test", "email-after@example.test"
	external := runtimeProviderIdentity(t, capture.AdminURL, previous)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now())`, f.outsider, external.String())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE "user" SET email=$2 WHERE id=$1`, f.outsider, previous)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, f.admin)
	require.NoError(t, err)

	cfg, err := documentTestConfig(t)
	require.NoError(t, err)
	configureCoreNotificationFixture(t, cfg, capture.SMTPAddress)
	store := postgres.NewStore(pgscope.New(f.pool), cfg.Policy)
	svc, err := buildSpacesServices(ctx, f.pool, store, cfg, zap.NewNop())
	require.NoError(t, err)
	provider := kratos.NewClient(capture.AdminURL, capture.PublicURL)
	const mutation = `mutation($id:UUID!,$email:String!){
 adminChangeEmail(user:$id,email:$email,reason:"Verified offline",approver:{name:"Fixture Admin",role:"Platform admin"}){
    status user{id}
 }
}`
	var result struct {
		AdminChangeEmail struct {
			Status string
			User   *struct{ ID uuid.UUID }
		}
	}
	variables := map[string]any{"id": f.outsider, "email": replacement}
	f.served = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: svc.Services, Cfg: cfg}, Directives: resolver.Directives(),
	}), false, false)

	require.Equal(t, []string{"UNAVAILABLE"}, f.call(t, f.admin, mutation, variables, &result))
	svc.EmailChange = &app.EmailChangeService{Repository: store, Identities: provider, Audit: store.Audit()}
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.member, mutation, variables, &result))
	var notifyCount int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='identity.email_changed.v1' AND aggregate_id=$1`, f.outsider).Scan(&notifyCount))
	require.Zero(t, notifyCount)
	require.Empty(t, f.call(t, f.admin, mutation, variables, &result))
	require.Equal(t, "COMPLETED", result.AdminChangeEmail.Status)
	require.NotNil(t, result.AdminChangeEmail.User)
	require.Equal(t, f.outsider, result.AdminChangeEmail.User.ID)
	observed, err := provider.Identity(ctx, external)
	require.NoError(t, err)
	require.Equal(t, replacement, observed.Email)
	var stored string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT email FROM "user" WHERE id=$1`, f.outsider).Scan(&stored))
	require.Equal(t, replacement, stored)

	var correlation, initiator, effective uuid.UUID
	var payload []byte
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.correlation_id,a.initiator_id,a.effective_actor_id,o.payload
 FROM audit_entry a JOIN outbox o ON o.aggregate_id=a.subject_id AND o.payload->>'correlation_id'=a.correlation_id::text
 WHERE a.subject_id=$1 AND a.category='email_change' AND a.action='email_change' AND a.outcome='completed'
  AND o.kind='identity.email_changed.v1'`, f.outsider).Scan(&correlation, &initiator, &effective, &payload))
	require.Equal(t, f.admin, initiator)
	require.Equal(t, f.admin, effective)
	var invalidations int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry
 WHERE correlation_id=$1 AND category='email_change' AND action='session_invalidation' AND outcome='completed'`, correlation).Scan(&invalidations))
	require.Equal(t, 1, invalidations)
	var fact struct {
		Refs struct {
			Actors, Subjects []uuid.UUID
		}
		Correlation uuid.UUID `json:"correlation_id"`
		ActorFacts  map[uuid.UUID]struct {
			Previous string `json:"old_email"`
			New      string `json:"new_email"`
		} `json:"actor_facts"`
	}
	require.NoError(t, json.Unmarshal(payload, &fact))
	require.Equal(t, correlation, fact.Correlation)
	require.Equal(t, []uuid.UUID{f.outsider, f.admin}, fact.Refs.Actors)
	require.Equal(t, []uuid.UUID{f.outsider}, fact.Refs.Subjects)
	require.Len(t, fact.ActorFacts, 1)
	require.Equal(t, previous, fact.ActorFacts[f.outsider].Previous)
	require.Equal(t, replacement, fact.ActorFacts[f.outsider].New)

	replay := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
	require.NoError(t, store.WithIdentityWrite(replay, f.outsider, func(ctx context.Context, tx app.IdentityProjectionTx) error {
		completed, err := app.CompleteEmailChangeLocked(ctx, tx, correlation, func(context.Context) (*identity.Identity, error) {
			t.Fatal("the completed correlation was read from the provider again")
			return nil, nil
		})
		require.False(t, completed)
		return err
	}))
	for _, repeated := range []string{replacement, strings.ToUpper(replacement)} {
		variables["email"] = repeated
		require.Equal(t, []string{"EMAIL_CHANGE_NO_CHANGE"}, f.call(t, f.admin, mutation, variables, &result))
	}
	var rejected int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry
 WHERE subject_id=$1 AND initiator_id=$2 AND effective_actor_id=$2 AND category='email_change'
 AND action='email_change' AND outcome='failed' AND payload->>'outcome_detail'='no_change'`, f.outsider, f.admin).Scan(&rejected))
	require.Equal(t, 2, rejected)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='identity.email_changed.v1' AND aggregate_id=$1`, f.outsider).Scan(&notifyCount))
	require.Equal(t, 1, notifyCount)

	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, f.member)
	require.NoError(t, err)
	verifyConfirmedNotificationReceipts(t, ctx, f, store, cfg, previous, replacement)

	t.Run("unchanged address requires an audit entry", func(t *testing.T) {
		_, err := f.pool.Exec(ctx, `ALTER TABLE audit_entry RENAME TO audit_entry_unavailable`)
		require.NoError(t, err)
		codes := f.call(t, f.admin, mutation, variables, &result)
		_, err = f.pool.Exec(ctx, `ALTER TABLE audit_entry_unavailable RENAME TO audit_entry`)
		require.NoError(t, err)
		require.Equal(t, []string{"INTERNAL"}, codes)
	})

	t.Run("unconfirmed provider write returns pending", func(t *testing.T) {
		providerURL, err := url.Parse(capture.AdminURL)
		require.NoError(t, err)
		proxy := httputil.NewSingleHostReverseProxy(providerURL)
		unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch {
				http.Error(w, "provider write unavailable", http.StatusServiceUnavailable)
				return
			}
			proxy.ServeHTTP(w, r)
		}))
		t.Cleanup(unavailable.Close)
		svc.EmailChange.Identities = kratos.NewClient(unavailable.URL, capture.PublicURL)
		variables["email"] = "email-pending@example.test"
		require.Empty(t, f.call(t, f.admin, mutation, variables, &result))
		require.Equal(t, "PENDING", result.AdminChangeEmail.Status)
		require.Nil(t, result.AdminChangeEmail.User)
		var pending int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry
 WHERE subject_id=$1 AND category='email_change' AND action='email_change'
 AND outcome='pending' AND payload->>'outcome_detail'='provider_outcome_unknown'`, f.outsider).Scan(&pending))
		require.Equal(t, 1, pending)
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT email FROM "user" WHERE id=$1`, f.outsider).Scan(&stored))
		require.Equal(t, replacement, stored)
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='identity.email_changed.v1' AND aggregate_id=$1`, f.outsider).Scan(&notifyCount))
		require.Equal(t, 1, notifyCount)
	})

	// The address and its verification are one provider write. A provider that writes only the address, as the proxy
	// makes this one do, leaves it unverified, and the change fails instead of leaving that to a later verification.
	leftUnverified := func(t *testing.T, before, after string) (uuid.UUID, uuid.UUID) {
		var subject uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'Unverified','Profile','Unverified Profile')->>'user_id')::uuid`,
			"email-"+strings.TrimSuffix(before, "@example.test"), before).Scan(&subject))
		external := runtimeProviderIdentity(t, capture.AdminURL, before)
		_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now())`, subject, external.String())
		require.NoError(t, err)
		svc.EmailChange.Identities = addressOnlyProvider(t, capture.AdminURL, capture.PublicURL)
		codes := f.call(t, f.admin, mutation, map[string]any{"id": subject, "email": after}, &result)
		require.Equal(t, []string{"CONFLICT"}, codes)
		var failed, facts int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM audit_entry WHERE subject_id=$1 AND category='email_change' AND action='email_change' AND outcome='failed'
  AND payload->>'outcome_detail'='provider_address_unverified'),
 (SELECT count(*) FROM outbox WHERE kind='identity.email_changed.v1' AND aggregate_id=$1)`, subject).Scan(&failed, &facts))
		require.Equal(t, 1, failed)
		require.Zero(t, facts, "no confirmed change is announced")
		svc.EmailChange.Identities = provider
		return subject, external
	}
	completedFrom := func(t *testing.T, subject uuid.UUID) (oldEmail, newEmail string, facts int) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*), coalesce(max(payload->'actor_facts'->$1::text->>'old_email'),''),
 coalesce(max(payload->'actor_facts'->$1::text->>'new_email'),'') FROM outbox WHERE kind='identity.email_changed.v1' AND aggregate_id=$1::text::uuid`,
			subject.String()).Scan(&facts, &oldEmail, &newEmail))
		return oldEmail, newEmail, facts
	}

	t.Run("a retried change keeps the address it started from", func(t *testing.T) {
		subject, external := leftUnverified(t, "unverified-before@example.test", "unverified-after@example.test")
		// the provider now holds the new address unverified, and holds nothing of the original: the same change, retried
		// through the real provider, writes it again with its verification and completes with the address verified at the
		// provider, where the address alone would have answered that nothing changes
		require.Empty(t, f.call(t, f.admin, mutation, map[string]any{"id": subject, "email": "unverified-after@example.test"}, &result))
		require.Equal(t, "COMPLETED", result.AdminChangeEmail.Status)
		var email string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT email FROM "user" WHERE id=$1`, subject).Scan(&email))
		require.Equal(t, "unverified-after@example.test", email, "the projection follows the completed change")
		old, now, facts := completedFrom(t, subject)
		require.Equal(t, 1, facts, "the completed change is announced once")
		require.Equal(t, "unverified-before@example.test", old, "the announcement, and the notice to the old address, name the address the change started from")
		require.Equal(t, "unverified-after@example.test", now)
		held, err := provider.Identity(ctx, external)
		require.NoError(t, err)
		require.Equal(t, "unverified-after@example.test", held.Email)
		require.True(t, held.EmailVerified, "the completed change leaves the provider holding the new address verified")
	})

	t.Run("a change to another address starts from the original, not from the address an attempt left unverified", func(t *testing.T) {
		subject, _ := leftUnverified(t, "leftover-before@example.test", "leftover-abandoned@example.test")
		require.Empty(t, f.call(t, f.admin, mutation, map[string]any{"id": subject, "email": "leftover-after@example.test"}, &result))
		require.Equal(t, "COMPLETED", result.AdminChangeEmail.Status)
		old, now, facts := completedFrom(t, subject)
		require.Equal(t, 1, facts)
		require.Equal(t, "leftover-before@example.test", old)
		require.Equal(t, "leftover-after@example.test", now)
	})

	t.Run("a retry that started from a settled attempt is refused when another change settled first", func(t *testing.T) {
		// The retry takes its starting address from the attempt that left the address unverified; a same-address retry that
		// completes before it begins makes that address stale, and the begin transaction refuses it instead of announcing
		// the stale address as the previous one.
		subject, external := leftUnverified(t, "stale-before@example.test", "stale-b@example.test")
		raced := &settledHook{Repository: svc.EmailChange.Audit, after: func() {
			var inner = result
			require.Empty(t, f.call(t, f.admin, mutation, map[string]any{"id": subject, "email": "stale-b@example.test"}, &inner))
			require.Equal(t, "COMPLETED", inner.AdminChangeEmail.Status)
		}}
		svc.EmailChange.Audit = raced
		t.Cleanup(func() { svc.EmailChange.Audit = raced.Repository })
		require.Equal(t, []string{"CONFLICT"}, f.call(t, f.admin, mutation, map[string]any{"id": subject, "email": "stale-c@example.test"}, &result))
		old, now, facts := completedFrom(t, subject)
		require.Equal(t, 1, facts, "only the retry that completed first is announced")
		require.Equal(t, "stale-before@example.test", old)
		require.Equal(t, "stale-b@example.test", now)
		held, err := provider.Identity(ctx, external)
		require.NoError(t, err)
		require.Equal(t, "stale-b@example.test", held.Email, "the refused change wrote nothing")
		require.True(t, held.EmailVerified)
	})

	t.Run("completion refuses an address the provider holds unverified", func(t *testing.T) {
		var correlation uuid.UUID
		actor := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
		unfinished := &audit.Write{Category: audit.CategoryEmailChange, Action: "email_change", SubjectID: &f.outsider, InitiatorRole: audit.InitiatorPlatformAdmin,
			Payload: json.RawMessage(`{"old_email":"completion-before@example.test","new_email":"completion-after@example.test","reason":"r","approver":{"name":"n","role":"r"}}`)}
		require.NoError(t, store.WithIdentityWrite(actor, f.outsider, func(ctx context.Context, tx app.IdentityProjectionTx) error {
			require.NoError(t, tx.Audit().BeginIntent(ctx, unfinished))
			correlation = *unfinished.CorrelationID
			return nil
		}))
		var before int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='identity.email_changed.v1' AND aggregate_id=$1`, f.outsider).Scan(&before))
		observed := &identity.Identity{Email: "completion-after@example.test", EmailVerified: false, UpdatedAt: time.Now()}
		var completed bool
		var refused error
		require.NoError(t, store.WithIdentityWrite(actor, f.outsider, func(ctx context.Context, tx app.IdentityProjectionTx) error {
			completed, refused = app.CompleteEmailChangeLocked(ctx, tx, correlation, func(context.Context) (*identity.Identity, error) { return observed, nil })
			return nil
		}))
		require.ErrorIs(t, refused, domain.ErrConflict)
		require.False(t, completed)
		var after int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='identity.email_changed.v1' AND aggregate_id=$1`, f.outsider).Scan(&after))
		require.Equal(t, before, after, "no change is announced for an address the provider holds unverified")
		var stored string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT email FROM "user" WHERE id=$1`, f.outsider).Scan(&stored))
		require.Equal(t, replacement, stored, "the projection keeps the address it held")
		// verified, the same observation completes
		observed.EmailVerified = true
		require.NoError(t, store.WithIdentityWrite(actor, f.outsider, func(ctx context.Context, tx app.IdentityProjectionTx) error {
			completed, refused = app.CompleteEmailChangeLocked(ctx, tx, correlation, func(context.Context) (*identity.Identity, error) { return observed, nil })
			return refused
		}))
		require.True(t, completed)
	})

	t.Run("address receipts follow current membership and erasure", func(t *testing.T) {
		const before = "discarded-before@example.test"
		var subject uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph('email-erasure-subject',$1,'Discarded','Profile','Discarded Profile')->>'user_id')::uuid`, before).Scan(&subject))
		subjectExternal := runtimeProviderIdentity(t, capture.AdminURL, before)
		_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now())`, subject, subjectExternal.String())
		require.NoError(t, err)
		svc.EmailChange.Identities = provider
		changeEmail := func(address string) app.OutboxMessage {
			require.Empty(t, f.call(t, f.admin, mutation, map[string]any{"id": subject, "email": address}, &result))
			require.Equal(t, "COMPLETED", result.AdminChangeEmail.Status)
			event := app.OutboxMessage{Kind: "identity.email_changed.v1", AggregateID: subject}
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM outbox WHERE kind=$1 AND aggregate_id=$2 ORDER BY id DESC LIMIT 1`,
				event.Kind, subject).Scan(&event.ID))
			return event
		}
		consumer := &app.NotificationConsumer{Actor: svc.CoreServiceActor, Apply: store.MaterializeNotification, Logger: zap.NewNop(), Origin: "https://notifications.example.test"}
		live := changeEmail("discarded-after@example.test")
		require.NoError(t, consumer.Handle(ctx, live))
		var purposes []string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT purpose FROM notification_delivery WHERE outbox_id=$1)`, live.ID).Scan(&purposes))
		require.ElementsMatch(t, []string{"identity_email_changed_old_address", "identity_email_changed_new_address", "platform_admin_user_email_changed"}, purposes)
		event := changeEmail("discarded-final@example.test")
		scrubActorForTest(t, store, f.admin, subject)
		require.NoError(t, consumer.Handle(ctx, event))
		var complete bool
		var copies int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT notification_intake_complete,
 (SELECT count(*) FROM notification_delivery WHERE outbox_id=$1) FROM outbox WHERE id=$1`, event.ID).Scan(&complete, &copies))
		require.True(t, complete)
		require.Zero(t, copies)
	})
}

// settledHook runs a callback right after the first read of an email change's newest settlement: a change that settles between
// that read and the begin transaction, as a concurrent request would.
type settledHook struct {
	audit.Repository
	fired atomic.Bool
	after func()
}

func (h *settledHook) FindLatestEmailChangeSettlement(ctx context.Context, subject uuid.UUID) (*audit.Entry, error) {
	entry, err := h.Repository.FindLatestEmailChangeSettlement(ctx, subject)
	if h.fired.CompareAndSwap(false, true) { // the callback's own change reads the settlement too, and must not run it again
		h.after()
	}
	return entry, err
}

// addressOnlyProvider is the provider with the verification left out of every patch it receives.
func addressOnlyProvider(t *testing.T, adminURL, publicURL string) *kratos.Client {
	t.Helper()
	providerURL, err := url.Parse(adminURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(providerURL)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			var operations []map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&operations))
			operations = slices.DeleteFunc(operations, func(operation map[string]any) bool { return operation["path"] == "/verifiable_addresses" })
			body, err := json.Marshal(operations)
			require.NoError(t, err)
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return kratos.NewClient(server.URL, publicURL)
}

func verifyConfirmedNotificationReceipts(t *testing.T, ctx context.Context, f *documentFixture, store *postgres.Store, cfg *config.Config, previous, replacement string) {
	t.Helper()
	const source = "identity.email_changed.v1"
	const origin = "https://notifications.example.test"
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	ctx = app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
	// Membership and administrator roles change after the confirmed fact, before intake.
	spaces := []uuid.UUID{f.space, uuid.Nil, uuid.Nil}
	names := []string{"Documents", "Shared email scope", "Separate email scope"}
	for i := 1; i < len(spaces); i++ {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,$2,'{"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$3 AND entity_type='account'),$3,p_creator_roles=>false)`,
			"email-scope-"+uuid.NewString(), names[i], f.admin).Scan(&spaces[i]))
	}
	singleAdmin, _ := convOtherActor(t, f.pool, "email-scope-admin", "One scope admin")
	_, err = f.pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text IN ('admin','lead')`, f.admin, spaces[0])
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 SELECT $1,id,'member' FROM unnest($2::uuid[]) id`, f.outsider, spaces)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES
 ($1,$2,'admin'),($1,$3,'lead'),($4,$3,'admin'),($4,$5,'lead'),($6,$5,'admin'),($7,$2,'lead')`,
		f.member, spaces[0], spaces[1], f.admin, spaces[2], singleAdmin, f.outsider)
	require.NoError(t, err)
	handles := make([]string, len(spaces))
	for i, scope := range spaces {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, scope).Scan(&handles[i]))
	}
	logger := zap.NewNop()
	handler := &app.NotificationConsumer{Apply: store.MaterializeNotification, Actor: core, Logger: logger, Origin: origin}
	event := app.OutboxMessage{Kind: source, AggregateID: f.outsider}
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM outbox WHERE kind=$1 AND aggregate_id=$2`, source, f.outsider).Scan(&event.ID))
	_, err = f.pool.Exec(ctx, `ALTER TABLE "user" RENAME COLUMN first_name TO fixture_first_name_unavailable`)
	require.NoError(t, err)
	intakeErr := handler.Handle(ctx, event)
	_, err = f.pool.Exec(ctx, `ALTER TABLE "user" RENAME COLUMN fixture_first_name_unavailable TO first_name`)
	require.NoError(t, err)
	require.ErrorContains(t, intakeErr, "column u.first_name does not exist")
	var partialCopies int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1`, event.ID).Scan(&partialCopies))
	require.Zero(t, partialCopies, "an incomplete audience read must leave all four purposes eligible for retry")

	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	var bindings []kind.Binding
	for _, binding := range registry.Bindings {
		if binding.Kind == source && binding.Capability == app.NotificationCapability {
			bindings = append(bindings, binding)
		}
	}
	require.Len(t, bindings, 1)
	outbox := coreOutbox{bindings: bindings, handlers: map[string]app.ConsumerHandler{app.NotificationHandlerName: handler},
		deadLetters: store, backoff: []time.Duration{time.Second}}
	type receiptKey struct {
		purpose string
		actor   uuid.UUID
	}
	captured := make(map[receiptKey]app.NotificationDelivery)
	var capturing sync.Mutex // the drain sends each delivery on its own
	worker, err := notificationDeliveryWorker(ctx, store, bindings, cfg.Notifications, cfg.Public.Boot.VAPIDPublicKey, origin, matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.NoError(t, err)
	worker.Policy = fixtureDeliveryPolicy
	send := worker.Send
	worker.Send = func(ctx context.Context, delivery app.NotificationDelivery) error {
		if err := send(ctx, delivery); err != nil {
			return err
		}
		key := receiptKey{delivery.Purpose, *delivery.Recipient}
		capturing.Lock()
		defer capturing.Unlock()
		assert.NotContains(t, captured, key)
		captured[key] = delivery
		return nil
	}
	require.NoError(t, serveWithOutbox(ctx, store, outbox, testBroker(t, runtimeStartupNATS(t)), logger, func(ctx context.Context) error {
		require.Eventually(t, func() bool {
			var complete bool
			err := f.pool.QueryRow(ctx, `SELECT notification_intake_complete FROM outbox WHERE kind=$1 AND aggregate_id=$2`,
				source, f.outsider).Scan(&complete)
			return err == nil && complete
		}, 8*time.Second, 25*time.Millisecond)
		return worker.Drain(ctx)
	}))
	require.Len(t, captured, 6)
	var cleared int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery d JOIN outbox o ON o.id=d.outbox_id
 WHERE o.kind=$1 AND o.aggregate_id=$2 AND d.purpose IN ('identity_email_changed_old_address','identity_email_changed_new_address')
 AND d.state='sent' AND d.destination IS NULL AND d.payload IS NULL`, source, f.outsider).Scan(&cleared))
	require.Equal(t, 2, cleared)
	for _, expected := range []struct {
		purpose, address, subject, copy string
		actor                           uuid.UUID
		spaces                          []int
	}{
		{"identity_email_changed_old_address", previous, "Security alert: your Alkemio login email was changed", "e***@e***.test", f.outsider, nil},
		{"identity_email_changed_new_address", replacement, "Your Alkemio login email address was updated", replacement, f.outsider, nil},
		{"platform_admin_user_email_changed", "", "Email change on Alkemio:", "Verified offline", f.member, nil},
		{"space_admin_user_email_changed", "", "Login email change for Doc Opener", previous, f.member, []int{0, 1}},
		{"space_admin_user_email_changed", "", "Login email change for Doc Opener", previous, f.admin, []int{1, 2}},
		{"space_admin_user_email_changed", "", "Separate email scope: Login email change for Doc Opener", "an admin or lead of the Space", singleAdmin, []int{2}},
	} {
		row, found := captured[receiptKey{expected.purpose, expected.actor}]
		require.True(t, found, expected.purpose)
		require.Equal(t, expected.actor, *row.Recipient)
		var address app.NotificationAddress
		require.NoError(t, json.Unmarshal(row.Destination, &address))
		if expected.address != "" {
			require.Equal(t, expected.address, address.Address)
		}
		var raw []byte
		require.NoError(t, json.Unmarshal(row.Payload, &raw))
		email, err := mail.ReadMessage(bytes.NewReader(raw))
		require.NoError(t, err)
		require.Contains(t, email.Header.Get("Subject"), expected.subject)
		body, err := io.ReadAll(quotedprintable.NewReader(email.Body))
		require.NoError(t, err)
		require.Contains(t, string(body), expected.copy)
		if expected.address == previous {
			require.NotContains(t, string(body), replacement)
		}
		if expected.spaces != nil {
			for i, name := range names {
				link := origin + "/" + handles[i]
				if slices.Contains(expected.spaces, i) {
					require.Contains(t, string(body), name)
					require.Contains(t, string(body), link)
				} else {
					require.NotContains(t, string(body), name)
					require.NotContains(t, string(body), link)
				}
			}
		}
	}
}

func TestIssuedProfileRemovalNotifications(t *testing.T) {
	// Serial: starts its own service containers.
	unsetDocumentOpen(t)
	const source = "identity.user_profile_removed.v1"
	const purpose = "platform_admin_user_profile_removed"
	const title = "User profile deleted from the Alkemio platform"
	const address = "private-profile-removal@example.test"
	f := newDocumentFixture(t)
	capture := testkit.KratosCaptureWithMail(t)
	ctx := t.Context()
	external := runtimeProviderIdentity(t, capture.AdminURL, address)
	_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now())`, f.outsider, external.String())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE "user" SET email=$2 WHERE id=$1`, f.outsider, address)
	require.NoError(t, err)
	recipient, _ := convOtherActor(t, f.pool, "removal-recipient", "Removal Recipient")
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES ($1,platform_id(),'users-admin'),($2,platform_id(),'users-admin')`, f.admin, recipient)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
 SELECT actor.id,purpose.id,true,true,true FROM unnest($1::uuid[]) actor(id),attribute_type purpose
 WHERE purpose.kind='notification' AND purpose.namespace='core' AND purpose.name=$2`,
		[]uuid.UUID{f.admin, recipient}, purpose)
	require.NoError(t, err)

	cfg, err := documentTestConfig(t)
	require.NoError(t, err)
	cfg.Identity.KratosAdminURL, cfg.Identity.KratosPublicURL = capture.AdminURL, capture.PublicURL
	configureCoreNotificationFixture(t, cfg, capture.SMTPAddress)
	store := postgres.NewStore(pgscope.New(f.pool), cfg.Policy)
	logger := zap.NewNop()
	svc, err := buildSpacesServices(ctx, f.pool, store, cfg, logger)
	require.NoError(t, err)
	f.served = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: svc.Services, Cfg: cfg}, Directives: resolver.Directives(),
	}), false, false)

	const park = `mutation($id:UUID!,$mode:ParkMode!){parkActor(id:$id,mode:$mode){id mode}}`
	var result struct{ ParkActor struct{ Mode string } }
	vars := map[string]any{"id": f.outsider, "mode": "KEPT"}
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.member, park, vars, &result))
	for range 2 {
		require.Empty(t, f.call(t, f.admin, park, vars, &result))
		require.Equal(t, "KEPT", result.ParkActor.Mode)
	}
	scrubActorForTest(t, store, f.admin, f.outsider)
	scrubActorForTest(t, store, f.admin, f.outsider)

	var outboxID int64
	var count int
	var payload json.RawMessage
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id,payload,count(*) OVER () FROM outbox
 WHERE kind=$1 AND aggregate_id=platform_id()`, source).Scan(&outboxID, &payload, &count))
	require.Equal(t, 1, count)
	expected, err := json.Marshal(map[string]any{
		"removed_user_id": f.outsider, "operator_id": f.admin, "authoring": false,
		"refs": map[string][]uuid.UUID{"actors": {}, "subjects": {f.outsider}},
	})
	require.NoError(t, err)
	require.JSONEq(t, string(expected), string(payload))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry a JOIN parked_actor p ON p.id=a.subject_id
 WHERE a.subject_id=$1 AND a.initiator_id=$2 AND a.category='actor_parked' AND p.mode='scrub'`,
		f.outsider, f.admin).Scan(&count))
	require.Positive(t, count)

	core := svc.CoreServiceActor
	ctx = app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
	const origin = "https://notifications.example.test"
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	var bindings []kind.Binding
	for _, binding := range registry.Bindings {
		if binding.Kind == source && binding.Capability == app.NotificationCapability {
			bindings = append(bindings, binding)
		}
	}
	require.Len(t, bindings, 1)
	handler := &app.NotificationConsumer{Apply: store.MaterializeNotification, Actor: core, Logger: logger, Origin: origin}
	outbox := coreOutbox{bindings: bindings, handlers: map[string]app.ConsumerHandler{app.NotificationHandlerName: handler},
		deadLetters: store, backoff: []time.Duration{time.Second}}
	worker, err := notificationDeliveryWorker(ctx, store, bindings, cfg.Notifications, cfg.Public.Boot.VAPIDPublicKey, origin, matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.NoError(t, err)
	worker.Policy = fixtureDeliveryPolicy
	var pushReceived atomic.Int32
	pushServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pushReceived.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(pushServer.Close)
	// The test's Web Push endpoint is on 127.0.0.1, which the production client refuses, so it gets the server's own client.
	transports, err := loadNotificationTransports(ctx, store, cfg.Notifications, cfg.Public.Boot.VAPIDPublicKey, matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.NoError(t, err)
	transports.origin = origin
	transports.senders["webpush"] = (push.WebPush{Client: pushServer.Client(), Subscriber: cfg.Notifications.WebPush.Subject,
		PublicKey: *cfg.Public.Boot.VAPIDPublicKey, PrivateKey: cfg.Notifications.WebPush.PrivateKey}).Send
	worker.Send = transports.send
	pushKey, err := ecdh.P256().GenerateKey(rand.Reader)
	require.NoError(t, err)
	auth := make([]byte, 16)
	_, err = rand.Read(auth)
	require.NoError(t, err)
	keys, err := json.Marshal(app.WebPushKeys{
		Auth: base64.RawURLEncoding.EncodeToString(auth), P256DH: base64.RawURLEncoding.EncodeToString(pushKey.PublicKey().Bytes()),
	})
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,keys,status,last_active_at)
 SELECT $1,id,$2,$3,'active',now() FROM attribute_type WHERE namespace='push' AND name='transport.webpush'`, recipient, pushServer.URL, keys)
	require.NoError(t, err)
	detail := "user profile has been removed from the platform. User ID: " + f.outsider.String() + "."
	require.NoError(t, serveWithOutbox(ctx, store, outbox, testBroker(t, runtimeStartupNATS(t)), logger, func(ctx context.Context) error {
		require.Eventually(t, func() bool {
			var complete bool
			err := f.pool.QueryRow(ctx, `SELECT notification_intake_complete FROM outbox WHERE id=$1`, outboxID).Scan(&complete)
			return err == nil && complete
		}, 8*time.Second, 25*time.Millisecond)
		var rendered struct {
			Notifications struct {
				Edges []struct {
					Node struct {
						ID      uuid.UUID
						Type    string
						Payload struct {
							RemovedUserID uuid.UUID `json:"removed_user_id"`
							Body          string
						}
					}
				}
			}
		}
		const inbox = `{notifications(first:10){edges{node{id type payload}}}}`
		require.Empty(t, f.call(t, recipient, inbox, nil, &rendered))
		require.Len(t, rendered.Notifications.Edges, 1)
		item := rendered.Notifications.Edges[0].Node
		require.Equal(t, purpose, item.Type)
		require.Equal(t, f.outsider, item.Payload.RemovedUserID)
		require.Equal(t, "Hi Other, a "+detail, item.Payload.Body)
		require.Empty(t, f.call(t, f.admin, inbox, nil, &rendered))
		require.Empty(t, rendered.Notifications.Edges)

		var emailPayload []byte
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload FROM notification_delivery
 WHERE outbox_id=$1 AND recipient_id=$2 AND channel='email'`, outboxID, recipient).Scan(&payload))
		require.NoError(t, json.Unmarshal(payload, &emailPayload))
		email, err := mail.ReadMessage(bytes.NewReader(emailPayload))
		require.NoError(t, err)
		require.Equal(t, title, email.Header.Get("Subject"))
		body, err := io.ReadAll(quotedprintable.NewReader(email.Body))
		require.NoError(t, err)
		require.Contains(t, string(body), "Hi Other,")
		require.Contains(t, string(body), "a "+detail)
		require.NotContains(t, string(body), address)

		var push map[string]string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload FROM notification_delivery
 WHERE outbox_id=$1 AND recipient_id=$2 AND channel='push'`, outboxID, recipient).Scan(&push))
		require.Equal(t, map[string]string{"title": "User profile removed", "body": "A user profile has been removed from the platform", "url": "/",
			"notification": item.ID.String()}, push, "an activity push names the inbox row the same notice created")
		// A messenger app fetches that notice by node(id): its recipient reads it as their inbox shows it, nobody else
		// reads anything (messaging-app, 2026-12-30).
		var node struct {
			Node *struct {
				ID         uuid.UUID
				EntityType string
				Type       string
			}
		}
		const byID = `query($id:UUID!){node(id:$id){id entityType ... on Notification{type}}}`
		require.Empty(t, f.call(t, recipient, byID, map[string]any{"id": item.ID}, &node))
		require.NotNil(t, node.Node)
		require.Equal(t, item.ID, node.Node.ID)
		require.Equal(t, "notification", node.Node.EntityType)
		require.Equal(t, purpose, node.Node.Type)
		require.Empty(t, f.call(t, f.admin, byID, map[string]any{"id": item.ID}, &node))
		require.Nil(t, node.Node, "another person's inbox row is nothing to them")
		require.Empty(t, f.call(t, recipient, byID, map[string]any{"id": uuid.New()}, &node))
		require.Nil(t, node.Node, "an id that is no row of their inbox is nothing, though their inbox has one")
		return worker.Drain(ctx)
	}))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery
 WHERE outbox_id=$1 AND channel='email' AND state='sent' AND recipient_id=$2`, outboxID, recipient).Scan(&count))
	require.Equal(t, 1, count)
	// The activity stream is pushed to phones and tablets only (the user, 2026-12-30): the person's browser gets none,
	// and with no other device the push row ends as having no device to reach.
	require.Zero(t, pushReceived.Load(), "a browser gets no activity push")
	var pushState string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT state||'/'||COALESCE(outcome,'') FROM notification_delivery
 WHERE outbox_id=$1 AND recipient_id=$2 AND channel='push'`, outboxID, recipient).Scan(&pushState))
	require.Equal(t, "suppressed/endpoint_gone", pushState)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery
 WHERE outbox_id=$1 AND recipient_id=$2`, outboxID, f.admin).Scan(&count))
	require.Zero(t, count)

	// a SCRUB with no KEPT before it, over GraphQL, emits the same single fact; a repeat emits none
	vars = map[string]any{"id": f.member, "mode": "SCRUB"}
	for range 2 {
		require.Empty(t, f.call(t, f.admin, park, vars, &result))
	}
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload,count(*) OVER () FROM outbox
 WHERE kind=$1 AND aggregate_id=platform_id() AND payload->>'removed_user_id'=$2`, source, f.member.String()).Scan(&payload, &count))
	require.Equal(t, 1, count)
	require.JSONEq(t, fmt.Sprintf(`{"removed_user_id":%q,"operator_id":%q,"refs":{"actors":[],"subjects":[%q]},"authoring":false}`,
		f.member, f.admin, f.member), string(payload))
}
