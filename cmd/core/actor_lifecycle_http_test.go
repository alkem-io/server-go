package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/session"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestActorLifecycleKeptAndRestoreOverGraphQL(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	capture := testkit.KratosCapture(t)
	ctx := t.Context()
	require.NoError(t, capture.Install(ctx))
	id := runtimeProviderIdentity(t, capture.AdminURL, "lifecycle-kept@example.test")
	hostedIdentity := runtimeProviderIdentity(t, capture.AdminURL, "lifecycle-hosted@example.test")
	_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now()),($3,'kratos',$4,'bound',now())`, f.outsider, id.String(), f.admin, hostedIdentity.String())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES ($1,platform_id(),'users-admin'),($2,$3,'member')`, f.admin, f.outsider, f.space)
	require.NoError(t, err)

	// The provider is real; the Hydra fixture supplies one existing grant across the consent boundary.
	var revocations atomic.Int32
	grant := uuid.New()
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
 SELECT $1,$1,id,'test-device',jsonb_build_object('requester',$1::uuid,'provider_subject',$2::uuid,
 'consent_request_id',$3::uuid,'client_id','element','state','live','bound_at',now())
 FROM attribute_type WHERE namespace='core' AND name='matrix_device'`, f.outsider, id, grant)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint)
 SELECT $1,id,'parked-test-device' FROM attribute_type
 WHERE namespace='push' AND name='transport.fcm'`, f.outsider)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1,id,'{"language":"nl"}',$1 FROM attribute_type WHERE namespace='core' AND name='user_settings'`, f.outsider)
	require.NoError(t, err)
	hydra := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/oauth2/auth/sessions/consent" {
			http.NotFound(w, r)
			return
		}
		switch {
		case r.Method == http.MethodDelete && r.URL.Query().Get("consent_request_id") == strings.ReplaceAll(grant.String(), "-", ""):
			revocations.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Query().Get("subject") == id.String():
			_, _ = w.Write([]byte(`[{"consent_request":{"consent_request_id":` + strconv.Quote(grant.String()) + `}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hydra.Close)
	cfg, err := documentTestConfig(t)
	require.NoError(t, err)
	cfg.Identity.KratosAdminURL, cfg.Identity.KratosPublicURL = capture.AdminURL, capture.PublicURL
	cfg.Identity.HydraAdminURL = hydra.URL
	svc, err := buildSpacesServices(ctx, f.pool, f.store, cfg, zap.NewNop())
	require.NoError(t, err)
	provider := kratos.NewClient(capture.AdminURL, capture.PublicURL)
	runtime, err := openIdentityCapture(ctx, config.IdentityCapture{
		DatabaseURL: capture.CaptureDSN, PollInterval: 25 * time.Millisecond,
	}, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { runtime.close(ctx, 5*time.Second, zap.NewNop()) })
	f.served = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: svc.Services, Cfg: cfg}, Directives: resolver.Directives(),
	}), false, false)

	const park = `mutation($id:UUID!){parkActor(id:$id,mode:KEPT){id mode}}`
	const restore = `mutation($id:UUID!){restoreActor(id:$id){id actorType}}`
	var result struct {
		ParkActor    struct{ Mode string }
		RestoreActor struct {
			ID        uuid.UUID
			ActorType string
		}
	}
	vars := map[string]any{"id": f.outsider}
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.member, park, vars, &result))
	require.Empty(t, f.call(t, f.admin, park, vars, &result))
	require.Equal(t, "KEPT", result.ParkActor.Mode)
	require.Empty(t, f.call(t, f.admin, park, vars, &result)) // repeat is a no-op

	var borrowed, live, parked int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM credential WHERE actor_id=$1 OR resource_id=$1),
 (SELECT count(*) FROM "user" WHERE id=$1),(SELECT count(*) FROM parked_actor WHERE id=$1 AND mode='kept')`,
		f.outsider).Scan(&borrowed, &live, &parked))
	require.Equal(t, []int{0, 0, 1}, []int{borrowed, live, parked})
	// The outstanding provider observation is active until Core's queued deactivate runs.
	require.NoError(t, runtime.initialize(ctx, f.store, provider, svc.CoreServiceActor, 5*time.Second, zaptest.NewLogger(t, zaptest.Level(zap.WarnLevel))))
	workerContext, stopWorker := context.WithCancel(ctx)
	worker := make(chan error, 1)
	go func() { worker <- runtime.service.Run(workerContext, runtime.config.PollInterval) }()
	t.Cleanup(func() {
		stopWorker()
		select {
		case err := <-worker:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(10 * time.Second):
			t.Error("identity capture worker did not stop")
		}
	})
	awaitCapture := func(t *testing.T, identityID uuid.UUID) {
		t.Helper()
		require.EventuallyWithT(t, func(check *assert.CollectT) {
			var pending int
			assert.NoError(check, capture.Owner.QueryRow(ctx, `SELECT count(*) FROM kratos_outbox
 WHERE identity_id=$1`, identityID).Scan(&pending))
			assert.Zero(check, pending)
		}, 10*time.Second, 25*time.Millisecond)
	}
	actorType := func() string {
		t.Helper()
		var kind string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT entity_type::text FROM entity WHERE id=$1`, f.outsider).Scan(&kind))
		return kind
	}
	awaitCapture(t, id)
	require.Equal(t, "parked_actor", actorType(), "an old active hint cannot undo a pending keep")
	commands := svc.outbox.handlers[app.ActorLifecycleHandlerName]
	message := app.OutboxMessage{AggregateID: f.outsider}
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT kind,payload FROM outbox
 WHERE aggregate_id=$1 AND kind='identity.deactivate.v1'`, f.outsider).Scan(&message.Kind, &message.Payload))
	require.NoError(t, commands.Handle(ctx, message))
	awaitCapture(t, id)
	observed, err := provider.Identity(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "inactive", observed.State)

	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.member, restore, vars, &result))
	require.Empty(t, f.call(t, f.admin, restore, vars, &result))
	require.Equal(t, f.outsider, result.RestoreActor.ID)
	require.Equal(t, "user", result.RestoreActor.ActorType)
	// Generate a provider notice before the pending reactivate can change the inactive state.
	_, err = capture.Owner.Exec(ctx, `UPDATE identities SET updated_at=updated_at WHERE id=$1`, id)
	require.NoError(t, err)
	awaitCapture(t, id)
	require.Equal(t, "user", actorType(), "an old inactive hint cannot undo a pending restore")
	stale := message
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT kind,payload FROM outbox
 WHERE aggregate_id=$1 AND kind='identity.reactivate.v1'`, f.outsider).Scan(&message.Kind, &message.Payload))
	require.NoError(t, commands.Handle(ctx, message))
	require.NoError(t, commands.Handle(ctx, stale))
	observed, err = provider.Identity(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "active", observed.State)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE actor_id=$1 OR resource_id=$1`, f.outsider).Scan(&borrowed))
	require.Zero(t, borrowed)
	require.Equal(t, int32(1), revocations.Load())
	var deviceState, pushState, language string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT
 (SELECT value->>'state' FROM entity_actor_attribute WHERE entity_id=$1 AND state_key='test-device'),
 (SELECT status FROM push_subscription WHERE user_id=$1),
 (SELECT a.value->>'language' FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
  WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='user_settings')`, f.outsider).Scan(&deviceState, &pushState, &language))
	require.Equal(t, "revoked", deviceState)
	require.Equal(t, "disabled", pushState)
	require.Equal(t, "nl", language)

	// After confirmation, real provider state changes use the same writer with actor-free attribution.
	require.NoError(t, provider.SetIdentityActive(ctx, id, false))
	awaitCapture(t, id)
	require.Equal(t, "parked_actor", actorType())
	var executor uuid.UUID
	var reason string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT parked_by,reason FROM parked_actor WHERE id=$1`,
		f.outsider).Scan(&executor, &reason))
	require.Equal(t, svc.CoreServiceActor, executor)
	require.Equal(t, "capture", reason)
	require.NoError(t, provider.SetIdentityActive(ctx, id, true))
	awaitCapture(t, id)
	require.Equal(t, "user", actorType())

	require.NoError(t, provider.SetIdentityActive(ctx, hostedIdentity, false))
	awaitCapture(t, hostedIdentity)
	var hostedRemainsActive bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT
 EXISTS(SELECT FROM "user" WHERE id=$1) AND
 EXISTS(SELECT FROM audit_entry WHERE subject_id=$1 AND action='parking_blocked'
  AND outcome='refused' AND effective_actor_id=$2)`, f.admin, svc.CoreServiceActor).Scan(&hostedRemainsActive))
	require.True(t, hostedRemainsActive)

	t.Run("declared credential and address proofs", func(t *testing.T) {
		verifyAdditionalLifecycleProofs(t, f, capture, id, f.outsider, awaitCapture)
	})

	room, err := (&app.ConversationService{Rooms: f.store}).CreateConversation(
		app.WithActor(ctx, app.ActorContext{Requester: f.outsider, Effective: f.outsider}),
		app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{f.member}})
	require.NoError(t, err)
	var authoredMessage uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,1,id,$2,'{"body":"private","refs":{"actors":[],"subjects":[]}}' FROM attribute_type
 WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`, room, f.outsider).Scan(&authoredMessage))

	const scrub = `mutation($id:UUID!){parkActor(id:$id,mode:SCRUB){id mode}}`
	require.Empty(t, f.call(t, f.admin, park, vars, &result))
	require.Equal(t, "KEPT", result.ParkActor.Mode)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT kind,payload FROM outbox
 WHERE aggregate_id=$1 AND kind='identity.deactivate.v1' ORDER BY id DESC LIMIT 1`, f.outsider).
		Scan(&message.Kind, &message.Payload))
	stale = message
	_, err = f.pool.Exec(ctx, `UPDATE profile SET tagline='private',description='private' WHERE entity_id=$1`, f.outsider)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO audit_entry(category,action,subject_id,initiator_id,effective_actor_id,payload)
 VALUES('email_change','witness',$1,$2,$2,'{"old_email":"Before@Example.test","new_email":"After@Example.test","reason":"retained"}')`, f.outsider, f.admin)
	require.NoError(t, err)
	avatar, digest := uuid.New(), sha256.Sum256([]byte("scrubbed avatar"))
	_, err = f.pool.Exec(ctx, `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($2,encode($2,'hex'),1,true)),
 f AS (INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state,owner_entity_id)
  VALUES($1,entity_bucket($3),$2,'image/png',1,'avatar.png','{"format":"image/png","format_version":1,"imageWidth":1,"imageHeight":1}',$3,'attached',$3)),
 g AS (INSERT INTO gallery_item(owner_entity_id,file_id) VALUES($3,$1))
UPDATE profile SET avatar_file_id=$1 WHERE entity_id=$3`, avatar, digest[:], f.outsider)
	require.NoError(t, err)
	require.Empty(t, f.call(t, f.admin, scrub, vars, &result))
	require.Equal(t, "SCRUB", result.ParkActor.Mode)
	var avatarErased bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM file WHERE id=$1)
 AND EXISTS(SELECT FROM blob WHERE content_hash=$2 AND committed)`, avatar, digest[:]).Scan(&avatarErased))
	require.True(t, avatarErased, "SCRUB deletes the actor's gallery items and file rows; the bytes stay")
	var displayName string
	var privateRemoved bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT display_name,tagline IS NULL AND description IS NULL AND location IS NULL
 FROM profile WHERE entity_id=$1`, f.outsider).Scan(&displayName, &privateRemoved))
	require.Equal(t, "Deleted user", displayName)
	require.True(t, privateRemoved)
	var retainedSender uuid.UUID
	var scrubbedBody bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT sender_id,payload= '{"refs":{"actors":[],"subjects":[]}}'::jsonb
 FROM message WHERE id=$1`, authoredMessage).Scan(&retainedSender, &scrubbedBody))
	require.Equal(t, f.outsider, retainedSender)
	require.True(t, scrubbedBody)
	var erasedEmail, retainedReason string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload->>'old_email',payload->>'reason'
 FROM audit_entry WHERE subject_id=$1 AND action='witness'`, f.outsider).Scan(&erasedEmail, &retainedReason))
	require.Regexp(t, "^[0-9a-f]{64}$", erasedEmail)
	require.Equal(t, "retained", retainedReason)
	_, err = (&app.ActorResolver{Actors: f.store}).Resolve(ctx, f.outsider, id)
	require.ErrorIs(t, err, app.ErrUnauthenticated)
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, restore, vars, &result))
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, park, vars, &result))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT kind,payload FROM outbox
 WHERE aggregate_id=$1 AND kind='identity.delete.v1'`, f.outsider).Scan(&message.Kind, &message.Payload))
	require.NoError(t, commands.Handle(ctx, message))
	require.NoError(t, commands.Handle(ctx, stale))
	_, err = provider.Identity(ctx, id)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.Equal(t, int32(2), revocations.Load())
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, entity.AnonymousActorID, park, vars, &result))
}

func verifyAdditionalLifecycleProofs(t *testing.T, f *documentFixture, capture *testkit.KratosCaptureFixture, id, actor uuid.UUID, awaitCapture func(*testing.T, uuid.UUID)) {
	t.Helper()
	ctx := t.Context()
	var declared int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity_type_config config,
 jsonb_array_elements(config.options->'proof_pairs') proof
 WHERE config.entity_type='parked_actor'
 AND proof->>'source' IN ('identity_credentials','identity_verifiable_addresses')
 AND proof->>'operation' IN ('STATE_INACTIVE','STATE_ACTIVE')`).Scan(&declared))
	denied := []app.IdentityCaptureHint{
		{ID: 0, IdentityID: id, Source: "identities"},
		{ID: 1, IdentityID: uuid.New(), Source: "identities"},
		{ID: 1, IdentityID: id, Source: "other"},
	}
	if declared == 0 {
		denied = append(denied,
			app.IdentityCaptureHint{ID: 1, IdentityID: id, Source: "identity_credentials"},
			app.IdentityCaptureHint{ID: 1, IdentityID: id, Source: "identity_verifiable_addresses"})
	} else {
		require.Equal(t, 4, declared, "both observed states must be admitted for both sources")
		verifyDeclaredLifecycleTransitions(t, f, capture, id, actor, awaitCapture)
	}
	for _, hint := range denied {
		require.ErrorIs(t, f.store.WithIdentityCaptureWrite(ctx, id, func(ctx context.Context, tx app.IdentityCaptureTx) error {
			return tx.ApplyCapturedLifecycle(ctx, hint, "inactive", f.coreActor)
		}), domain.ErrInvalid)
	}
	var live bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM "user" WHERE id=$1)`, actor).Scan(&live))
	require.True(t, live)
}

func verifyDeclaredLifecycleTransitions(t *testing.T, f *documentFixture, capture *testkit.KratosCaptureFixture, id, actor uuid.UUID, awaitCapture func(*testing.T, uuid.UUID)) {
	t.Helper()
	ctx := t.Context()
	for _, step := range []struct {
		source, state, operation, kind string
	}{
		{"identity_credentials", "inactive", "STATE_INACTIVE", "parked_actor"},
		{"identity_credentials", "active", "STATE_ACTIVE", "user"},
		{"identity_verifiable_addresses", "inactive", "STATE_INACTIVE", "parked_actor"},
		{"identity_verifiable_addresses", "active", "STATE_ACTIVE", "user"},
	} {
		// The earliest notice in the batch determines the proof source. Commit that notice and the real
		// provider state change together so capture cannot see either one without the other.
		var hint int64
		require.NoError(t, pgx.BeginFunc(ctx, capture.Owner, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `INSERT INTO kratos_outbox(identity_id,source,op)
 VALUES($1,$2,'UPDATE') RETURNING id`, id, step.source).Scan(&hint); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE identities SET state=$2 WHERE id=$1`, id, step.state)
			return err
		}))
		awaitCapture(t, id)
		var witness bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT
 EXISTS(SELECT FROM entity WHERE id=$1 AND entity_type::text=$2) AND
 EXISTS(SELECT FROM audit_entry WHERE subject_id=$1 AND outcome='completed'
  AND effective_actor_id=$3 AND payload#>>'{proof,source}'=$4
  AND payload#>>'{proof,operation}'=$5 AND (payload#>>'{proof,capture_id}')::bigint=$6)`,
			actor, step.kind, f.coreActor, step.source, step.operation, hint).Scan(&witness))
		require.True(t, witness, "%s / %s", step.source, step.operation)
	}
}

func TestActorLifecycleDoesNotWriteForHostedAccountsOrStaleSelf(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	const park = `mutation($id:UUID!){parkActor(id:$id,mode:SCRUB){id}}`
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, park, map[string]any{"id": f.outsider}, nil))
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'users-admin')`, f.member)
	require.NoError(t, err)
	const invite = `mutation($space:UUID!,$actor:UUID!){
 invite(resource:$space,input:{actors:[$actor],roles:["member"]}){request{id}}
}`
	var result struct {
		Invite []struct{ Request struct{ ID uuid.UUID } }
	}
	require.Empty(t, f.call(t, f.admin, invite, map[string]any{"space": f.space, "actor": f.outsider}, &result))
	require.Len(t, result.Invite, 1)
	require.Equal(t, []string{"CONFLICT"}, f.call(t, f.member, park, map[string]any{"id": f.admin}, nil))
	var state, kind string
	var actions int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT
 (SELECT state FROM membership_request WHERE id=$1), (SELECT entity_type::text FROM entity WHERE id=$2),
 (SELECT count(*) FROM audit_entry WHERE subject_id=$2 AND category='actor_parked')`,
		result.Invite[0].Request.ID, f.admin).Scan(&state, &kind, &actions))
	require.Equal(t, "invited", state)
	require.Equal(t, "user", kind)
	require.Zero(t, actions)
}

func TestActorLifecycleEmitsOneProfileRemovalFact(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'users-admin')`, f.admin)
	require.NoError(t, err)
	const park = `mutation($id:UUID!,$mode:ParkMode!){parkActor(id:$id,mode:$mode){id}}`
	call := func(operator, subject uuid.UUID, mode string) []string {
		t.Helper()
		var result map[string]any
		return f.call(t, operator, park, map[string]any{"id": subject, "mode": mode}, &result)
	}
	const removalFacts = `SELECT aggregate_id,payload FROM outbox
 WHERE kind='identity.user_profile_removed.v1' AND payload->>'removed_user_id'=$1`
	require.Equal(t, []string{"FORBIDDEN"}, call(f.member, f.outsider, "KEPT"))
	var aggregate uuid.UUID
	var payload string
	require.ErrorIs(t, f.pool.QueryRow(ctx, removalFacts, f.outsider.String()).Scan(&aggregate, &payload), pgx.ErrNoRows)
	for _, test := range []struct {
		subject uuid.UUID
		mode    string
	}{{f.outsider, "KEPT"}, {f.member, "SCRUB"}} {
		require.Empty(t, call(f.admin, test.subject, test.mode))
		require.Empty(t, call(f.admin, test.subject, test.mode))
		if test.mode == "KEPT" {
			require.Empty(t, call(f.admin, test.subject, "SCRUB"))
		}
		rows, err := f.pool.Query(ctx, removalFacts, test.subject.String())
		require.NoError(t, err)
		require.True(t, rows.Next())
		require.NoError(t, rows.Scan(&aggregate, &payload))
		require.False(t, rows.Next(), "repeat or kept-to-scrub emitted again")
		require.NoError(t, rows.Err())
		rows.Close()
		require.Equal(t, entity.PlatformID, aggregate)
		require.JSONEq(t, fmt.Sprintf(`{"removed_user_id":%q,"operator_id":%q,
 "refs":{"actors":[],"subjects":[%q]},"authoring":false}`, test.subject, f.admin, test.subject), payload)
	}
}

func TestActorLifecycleRetainsOrganizationVerification(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.coreActor, Effective: f.coreActor})
	organization, _, err := (app.Creation{Repo: f.store}).CreateOrganization(
		ctx, entity.PlatformID, f.coreActor, nil, app.CreationProfile{Name: "Verified organization"})
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE organization SET verification_state='verification_pending',verification_requested_at=now()
 WHERE id=$1`, organization)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE organization SET verified_by=$2,verified_at=now(),
 verification_state='manually_verified',legal_name='Verification fixture' WHERE id=$1`, organization, f.member)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'users-admin')`, f.admin)
	require.NoError(t, err)
	vars := map[string]any{"id": organization}
	var result map[string]any
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){parkActor(id:$id,mode:KEPT){id}}`, vars, &result))
	var verifier uuid.UUID
	var recordedName string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT verified_by,retained->>'legal_name' FROM parked_actor WHERE id=$1`, organization).
		Scan(&verifier, &recordedName))
	require.Equal(t, f.member, verifier)
	require.Equal(t, "Verification fixture", recordedName)
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){restoreActor(id:$id){id actorType}}`, vars, &result))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT verified_by,legal_name FROM organization WHERE id=$1 AND verification_state='manually_verified'`, organization).
		Scan(&verifier, &recordedName))
	require.Equal(t, f.member, verifier)
	require.Equal(t, "Verification fixture", recordedName)
}

func TestActorLifecycleDoesNotRestoreBrowserSessions(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	subject, unparked := uuid.New(), uuid.New()
	_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at) VALUES
 ($1,'kratos',$2,'bound',now()),($3,'kratos',$4,'bound',now())`, f.outsider, subject.String(), f.member, unparked.String())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'users-admin')`, f.admin)
	require.NoError(t, err)
	redis := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, redis.Close()) })
	require.NoError(t, redis.Ping(ctx).Err())
	cookies := &middleware.SessionConfig{Store: redisadapter.NewStore(redis, time.Hour, time.Hour),
		CookieName: "w7-restore-test", Key: []byte(strings.Repeat("t", 32)), IdleTTL: time.Hour}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	const issuer, audience = "https://hydra.example.test/", "alkemio-web"
	authConfig := buildAuthConfig(ctx, &config.Config{}, f.store, cookies)
	authConfig.Bearer = middleware.NewHydraBearer(issuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, []string{audience})
	auth := middleware.ForwardAuth(authConfig, zap.NewNop())
	cookie := func(actor, identity uuid.UUID, issued, authenticated int64) *http.Cookie {
		t.Helper()
		now := time.Now()
		sid, err := cookies.Store.Create(ctx, &session.Session{ActorID: actor, Sub: identity, CreatedAt: issued, AuthenticatedAt: authenticated,
			AbsoluteExpiresAt: now.Add(time.Hour).Unix(), ExpiresAt: now.Add(time.Hour).Unix()})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cookies.Store.Destroy(context.WithoutCancel(ctx), sid, "test-complete")) })
		return cookies.SessionCookie(middleware.SignSession(sid, cookies.Key), 3600)
	}
	admit := func(cookie *http.Cookie, status int) {
		t.Helper()
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, gatewayAppAuth, nil)
		request.AddCookie(cookie)
		response := httptest.NewRecorder()
		auth.ServeHTTP(response, request)
		require.Equal(t, status, response.Code, response.Body.String())
	}
	admitBearer := func(actor, identity uuid.UUID, issuedAt *int64, status int, authenticated ...int64) {
		t.Helper()
		claims := jwt.MapClaims{"iss": issuer, "aud": audience, "sub": identity.String(),
			"alkemio_actor_id": actor, "exp": time.Now().Add(time.Hour).Unix()}
		if issuedAt != nil {
			claims["iat"] = *issuedAt
		}
		if len(authenticated) != 0 {
			claims["ext"] = map[string]int64{app.ClaimAuthenticatedAt: authenticated[0]}
		}
		token, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(key)
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, gatewayAppAuth, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		auth.ServeHTTP(response, request)
		require.Equal(t, status, response.Code, response.Body.String())
	}

	issued := time.Now().Add(-time.Minute).Unix()
	existing := cookie(f.outsider, subject, issued, 0)
	normal := cookie(f.member, unparked, issued, 0)
	admit(existing, http.StatusNoContent)
	admit(normal, http.StatusNoContent)
	admitBearer(f.outsider, subject, &issued, http.StatusNoContent)
	vars := map[string]any{"id": f.outsider}
	var result map[string]any
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){parkActor(id:$id,mode:KEPT){id}}`, vars, &result))
	admit(existing, http.StatusUnauthorized)
	var cutoff int64
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT floor(EXTRACT(epoch FROM sessions_not_before))::bigint
 FROM identity_binding WHERE provider='kratos' AND external_id=$1`, subject.String()).Scan(&cutoff))
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){restoreActor(id:$id){id}}`, vars, &result))
	admit(existing, http.StatusUnauthorized)
	admit(cookie(f.outsider, subject, cutoff, 0), http.StatusUnauthorized)
	admit(normal, http.StatusNoContent)
	admitBearer(f.outsider, subject, &issued, http.StatusUnauthorized)
	admitBearer(f.outsider, subject, &cutoff, http.StatusUnauthorized)
	admitBearer(f.outsider, subject, nil, http.StatusUnauthorized)
	admitBearer(f.member, unparked, nil, http.StatusNoContent)
	require.Eventually(t, func() bool { return time.Now().Unix() > cutoff }, 5*time.Second, 20*time.Millisecond)
	fresh := time.Now().Unix()
	admit(cookie(f.outsider, subject, fresh, fresh), http.StatusNoContent)
	admitBearer(f.outsider, subject, &fresh, http.StatusNoContent)
	admit(cookie(f.outsider, subject, fresh, issued), http.StatusUnauthorized)
	admitBearer(f.outsider, subject, &fresh, http.StatusUnauthorized, issued)
}

func TestActorLifecycleProviderCommands(t *testing.T) {
	capture := testkit.KratosCapture(t)
	client := kratos.NewClient(capture.AdminURL, capture.PublicURL)
	id := runtimeProviderIdentity(t, capture.AdminURL, "lifecycle@example.test")
	ctx := t.Context()
	for _, state := range []struct {
		name   string
		active bool
	}{{"inactive", false}, {"active", true}} {
		require.NoError(t, client.SetIdentityActive(ctx, id, state.active))
		observed, err := client.Identity(ctx, id)
		require.NoError(t, err)
		require.Equal(t, state.name, observed.State)
	}
	require.NoError(t, client.DeleteIdentity(ctx, id))
	_, err := client.Identity(ctx, id)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.NoError(t, client.DeleteIdentity(ctx, id))
}

func TestActorLifecycleRequiresNewProviderAuthentication(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	capture := testkit.KratosCapture(t)
	ctx := t.Context()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	browser := &http.Client{Jar: jar, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request := func(method, address, body, contentType string, into any, status ...int) http.Header {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, address, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", contentType)
		res, err := browser.Do(req)
		require.NoError(t, err)
		defer func() { require.NoError(t, res.Body.Close()) }()
		require.Contains(t, status, res.StatusCode)
		if into != nil {
			require.NoError(t, json.NewDecoder(res.Body).Decode(into))
		}
		return res.Header
	}
	const email, password = "lifecycle-login@example.test", "a test password with 19 letters"
	var created struct{ ID uuid.UUID }
	request(http.MethodPost, capture.AdminURL+"/admin/identities", fmt.Sprintf(`{
 "schema_id":"default","traits":{"email":%q,"accepted_terms":true,"name":{"first":"Lifecycle","last":"Tester"}},
 "credentials":{"password":{"config":{"password":%q}}}}`, email, password), "application/json", &created, http.StatusCreated)
	_, err = f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at) VALUES($1,'kratos',$2,'bound',now())`, f.outsider, created.ID.String())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, f.admin)
	require.NoError(t, err)
	kratosLogin := func(refresh string) {
		t.Helper()
		var flow kratosBrowserFlow
		request(http.MethodGet, capture.PublicURL+"/self-service/login/browser"+refresh, "", "", &flow, http.StatusOK)
		request(http.MethodPost, capture.PublicURL+"/self-service/login?flow="+flow.ID.String(),
			fmt.Sprintf(`{"method":"password","password":%q,"identifier":%q,"csrf_token":%q}`, password, email, flow.csrf(t)),
			"application/json", nil, http.StatusOK)
	}
	kratosLogin("")

	router := chi.NewRouter()
	core := httptest.NewUnstartedServer(router)
	t.Cleanup(core.Close)
	origin := "http://" + core.Listener.Addr().String()
	issuer, admin, _ := runtimeStartupHydra(t, origin, true)
	cfg, err := documentTestConfig(t)
	require.NoError(t, err)
	cfg.Identity.Enabled, cfg.Identity.PublicBaseURL, cfg.Public.KratosPublicBaseURL = true, origin, capture.PublicURL
	cfg.Identity.HydraAdminURL, cfg.Identity.KratosAdminURL, cfg.Identity.KratosPublicURL = admin, capture.AdminURL, capture.PublicURL
	cfg.Identity.OIDC = config.OIDC{IssuerURL: issuer + "/", ClientID: "alkemio-web-go", RedirectURI: origin + "/api/auth/oidc/callback",
		JWKSURL: issuer + "/.well-known/jwks.json", AudAllowList: []string{"alkemio-web"}, HTTPTimeout: 5 * time.Second}
	cfg.Identity.OIDCPlaceholders = map[string]string{"public_origin": origin, "synapse_public_url": "http://synapse.test",
		"synapse_client_secret": "fixture", "element_web_origin": "http://element.test"}
	source := pgscope.New(f.pool)
	provider, err := buildIdentityRuntime(ctx, cfg, f.store, postgres.NewIdentityLookups(pgscope.NewIdentityQueries(source), f.store), zap.NewNop())
	require.NoError(t, err)
	redis := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, redis.Close()) })
	store := redisadapter.NewStore(redis, time.Hour, time.Hour)
	handoffs := redisadapter.NewAppHandoffStore(redis)
	cookies := &middleware.SessionConfig{Store: store, CookieName: "alkemio_w7_provider", Key: []byte(strings.Repeat("w", 32)), IdleTTL: time.Hour}
	require.NoError(t, httpadapter.Routes(ctx, router, httpadapter.Deps{Session: cookies, OIDC: cfg.Identity.OIDC, OIDCProvider: provider.provider,
		AppHandoffs:        handoffs,
		SecondFactorWays:   provider.kratos.SecondFactorWays,
		SecondFactorStatus: (&app.ActorResolver{Actors: f.store}).SecondFactorRequirement,
		PreAuthKey:         strings.Repeat("cc", 32), AbsoluteTTL: time.Hour, Logger: zap.NewNop(), Matrix: cfg.Matrix}))
	router.Get(gatewayAppAuth, middleware.ForwardAuth(buildAuthConfig(ctx, cfg, f.store, cookies), zap.NewNop()).ServeHTTP)
	core.Start()

	redirect := func(address string) *url.URL {
		t.Helper()
		h := request(http.MethodGet, address, "", "", nil, http.StatusFound, http.StatusSeeOther)
		base, err := url.Parse(address)
		require.NoError(t, err)
		location := h.Get("Location")
		require.NotEmpty(t, location)
		next, err := base.Parse(location)
		require.NoError(t, err)
		return next
	}
	beginLogin := func() *url.URL {
		return redirect(redirect(origin + "/api/auth/oidc/login").String())
	}
	callback := func(login *url.URL) *url.URL {
		t.Helper()
		consent := redirect(redirect(login.String()).String())
		require.Equal(t, "/api/oidc/consent", consent.Path)
		callback := redirect(redirect(consent.String()).String())
		require.Equal(t, "/api/auth/oidc/callback", callback.Path)
		return callback
	}
	coreSession := func(at *url.URL) *session.Session {
		t.Helper()
		for _, cookie := range jar.Cookies(at) {
			if cookie.Name == cookies.CookieName {
				sid, ok := middleware.VerifySessionCookie(cookie.Value, cookies.Key)
				require.True(t, ok)
				sess, err := store.Get(ctx, sid)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, store.Destroy(context.WithoutCancel(ctx), sid, "test-complete")) })
				return sess
			}
		}
		t.Fatal("Core did not issue a session cookie")
		return nil
	}
	first := callback(beginLogin())
	redirect(first.String())
	original := coreSession(first)
	require.Positive(t, original.AuthenticatedAt)
	require.False(t, original.AAL2)
	require.NotNil(t, original.SecondFactorWays)
	require.Zero(t, *original.SecondFactorWays)
	// Inspect the placement after the callback verified the signed ID token.
	var idClaims, accessClaims jwt.MapClaims
	_, _, err = jwt.NewParser().ParseUnverified(original.IDToken, &idClaims)
	require.NoError(t, err)
	require.Equal(t, "aal1", idClaims[app.ClaimACR])
	_, _, err = jwt.NewParser().ParseUnverified(original.AccessToken, &accessClaims)
	require.NoError(t, err)
	require.NotContains(t, accessClaims, app.ClaimACR)
	require.Equal(t, "aal1", accessClaims["ext"].(map[string]any)[app.ClaimACR])
	issuedCode := callback(beginLogin())
	jar.SetCookies(first, []*http.Cookie{cookies.ClearSessionCookie()})

	vars := map[string]any{"id": f.outsider}
	var operation map[string]any
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){parkActor(id:$id,mode:KEPT){id}}`, vars, &operation))
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){restoreActor(id:$id){id}}`, vars, &operation))
	var floor int64
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT floor(extract(epoch FROM sessions_not_before))::bigint FROM identity_binding WHERE actor_id=$1`, f.outsider).Scan(&floor))
	require.LessOrEqual(t, original.AuthenticatedAt, floor)
	var pending int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind IN ('identity.deactivate.v1','identity.reactivate.v1') AND published_at IS NULL`, f.outsider).Scan(&pending))
	require.Equal(t, 2, pending)

	require.Equal(t, "/login?app_signin=failed", request(http.MethodGet, issuedCode.String(), "", "", nil, http.StatusFound).Get("Location"))
	for _, cookie := range jar.Cookies(first) {
		require.NotEqual(t, cookies.CookieName, cookie.Name)
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {cfg.Identity.OIDC.ClientID}, "refresh_token": {original.RefreshToken}}
	request(http.MethodPost, issuer+"/oauth2/token", refresh.Encode(), "application/x-www-form-urlencoded", nil, http.StatusForbidden)
	stale := redirect(beginLogin().String())
	require.Equal(t, "/self-service/login/browser", stale.Path)
	require.Equal(t, "true", stale.Query().Get("refresh"))

	require.Eventually(t, func() bool { return time.Now().Unix() > floor }, 2*time.Second, 25*time.Millisecond)
	kratosLogin("?refresh=true")
	fresh := callback(beginLogin())
	redirect(fresh.String())
	authenticated := coreSession(fresh)
	require.Greater(t, authenticated.AuthenticatedAt, floor)
	request(http.MethodGet, origin+gatewayAppAuth, "", "", nil, http.StatusNoContent)

	admitBearer := func(token string, want int) {
		t.Helper()
		bearer, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+gatewayAppAuth, nil)
		require.NoError(t, err)
		bearer.Header.Set("Authorization", "Bearer "+token)
		res, err := (&http.Client{Timeout: 5 * time.Second}).Do(bearer)
		require.NoError(t, err)
		defer func() { require.NoError(t, res.Body.Close()) }()
		require.Equal(t, want, res.StatusCode)
	}
	admitBearer(authenticated.AccessToken, http.StatusNoContent)

	refresh.Set("refresh_token", authenticated.RefreshToken)
	var renewed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	request(http.MethodPost, issuer+"/oauth2/token", refresh.Encode(), "application/x-www-form-urlencoded", &renewed, http.StatusOK)
	var renewedClaims jwt.MapClaims
	_, _, err = jwt.NewParser().ParseUnverified(renewed.AccessToken, &renewedClaims)
	require.NoError(t, err)
	require.NotContains(t, renewedClaims, app.ClaimACR)
	require.Equal(t, "aal1", renewedClaims["ext"].(map[string]any)[app.ClaimACR])

	const verifier = "synthetic native handoff verifier"
	digest := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	redeem := func(bundle *session.Session, gatewayStatus, probeStatus int) {
		t.Helper()
		code, err := handoffs.Put(ctx, session.AppHandoff{Bundle: *bundle, Challenge: challenge, ReturnTo: "/spaces"})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/api/auth/oidc/app-handoff?code="+url.QueryEscape(code), nil)
		require.NoError(t, err)
		req.Header.Set("X-Alkemio-App-Verifier", verifier)
		res, err := browser.Do(req)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		require.Equal(t, http.StatusFound, res.StatusCode)
		require.Equal(t, "/spaces", res.Header.Get("Location"))
		require.Equal(t, bundle.AuthenticatedAt, coreSession(fresh).AuthenticatedAt)
		// Use the original cookie in both requests. Either refusal clears the browser cookie.
		probe, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/api/auth/oidc/id-token-hint", nil)
		require.NoError(t, err)
		for _, cookie := range jar.Cookies(probe.URL) {
			if cookie.Name == cookies.CookieName {
				probe.AddCookie(cookie)
			}
		}
		_, err = probe.Cookie(cookies.CookieName)
		require.NoError(t, err)
		status, err := (&http.Client{Timeout: 5 * time.Second}).Do(probe)
		require.NoError(t, err)
		require.NoError(t, status.Body.Close())
		require.Equal(t, probeStatus, status.StatusCode)
		request(http.MethodGet, origin+gatewayAppAuth, "", "", nil, gatewayStatus)
	}
	redeem(authenticated, http.StatusNoContent, http.StatusOK)

	// Keep the provider session live to test a reset racing a sign-in or token
	// grant that already had the original provider authentication.
	pendingCode := callback(beginLogin())
	operator := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
	var resetCutoff time.Time
	require.NoError(t, f.store.WithIdentityWrite(operator, f.outsider, func(ctx context.Context, tx app.IdentityProjectionTx) error {
		resetCutoff, err = tx.CutoffPlatformSessions(ctx, created.ID)
		return err
	}))
	require.GreaterOrEqual(t, resetCutoff.Unix(), authenticated.AuthenticatedAt)
	request(http.MethodGet, origin+gatewayAppAuth, "", "", nil, http.StatusUnauthorized)
	admitBearer(renewed.AccessToken, http.StatusUnauthorized)
	redeem(authenticated, http.StatusUnauthorized, http.StatusUnauthorized)
	require.Equal(t, "/login?app_signin=failed", request(http.MethodGet, pendingCode.String(), "", "", nil, http.StatusFound).Get("Location"))
	require.NotEmpty(t, renewed.RefreshToken)
	refresh.Set("refresh_token", renewed.RefreshToken)
	request(http.MethodPost, issuer+"/oauth2/token", refresh.Encode(), "application/x-www-form-urlencoded", nil, http.StatusForbidden)
	staleAfterReset := redirect(beginLogin().String())
	require.Equal(t, "/self-service/login/browser", staleAfterReset.Path)
	require.Equal(t, "true", staleAfterReset.Query().Get("refresh"))

	require.Eventually(t, func() bool { return time.Now().Unix() > resetCutoff.Unix() }, 2*time.Second, 25*time.Millisecond)
	kratosLogin("?refresh=true")
	freshAfterReset := callback(beginLogin())
	redirect(freshAfterReset.String())
	afterReset := coreSession(freshAfterReset)
	require.Greater(t, afterReset.AuthenticatedAt, resetCutoff.Unix())
	request(http.MethodGet, origin+gatewayAppAuth, "", "", nil, http.StatusNoContent)
	admitBearer(afterReset.AccessToken, http.StatusNoContent)
	redeem(afterReset, http.StatusNoContent, http.StatusOK)
}
