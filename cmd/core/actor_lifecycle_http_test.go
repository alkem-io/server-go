package main

import (
	"bytes"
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
	"slices"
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
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/hydra"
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
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func newParkingDocumentFixture(t *testing.T) *documentFixture {
	t.Helper()
	unsetDocumentOpen(t)
	// These tests disable File, and the mounted search worker requires File when enabled.
	t.Setenv("ELASTICSEARCH_URL", "")
	return newDocumentFixture(t)
}

func scrubActorForTest(t *testing.T, store *postgres.Store, caller, id uuid.UUID) {
	t.Helper()
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: caller, Effective: caller})
	require.NoError(t, (&app.ActorLifecycle{Repository: store}).Park(ctx, id, app.ParkActorRequest{Mode: app.ParkScrub}))
}

func restoreActorForTest(t *testing.T, store *postgres.Store, caller, id uuid.UUID) error {
	t.Helper()
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: caller, Effective: caller})
	return (&app.ActorLifecycle{Repository: store}).Restore(ctx, id)
}

func TestActorLifecycleKeepsGuests(t *testing.T) {
	// Serial: sets the environment for the test.
	f := newParkingDocumentFixture(t)
	var guest uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_guest_graph('Guest witness','guest-witness',now()+interval '1 hour')`).Scan(&guest))
	require.Empty(t, parkAsSelf(t, f, guest, "KEPT", false).Errors) // a guest session has no provider sign-in to refresh
	var retained string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT retained->>'session_ref' FROM parked_actor
 WHERE id=$1 AND parked_from='guest' AND mode='kept'`, guest).Scan(&retained))
	require.Equal(t, "guest-witness", retained)
}

func TestActorLifecycleKeepsTheDecisionOnAnArchivedApplication(t *testing.T) {
	// Serial: sets the environment for the test.
	f := newParkingDocumentFixture(t)
	ctx := t.Context()
	application := uuid.New()
	_, err := f.pool.Exec(ctx, `SELECT create_membership_request($1,$2,'membership_application',$3,NULL,ARRAY['member']::authz_credential_role[],
 NULL,'[]',NULL,$3,now(),NULL,NULL)`, application, f.space, f.outsider)
	require.NoError(t, err)
	decidedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	_, err = f.pool.Exec(ctx, `UPDATE membership_request SET state='rejected',decided_by=$2,decided_at=$3 WHERE id=$1`, application, f.admin, decidedAt)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'rejected')::authz_scalar WHERE entity_id=$1 AND fact_id='lifecycle_state'`, application)
	require.NoError(t, err)
	require.Empty(t, parkAsSelf(t, f, f.outsider, "SCRUB", true).Errors)
	var state string
	var decidedBy uuid.UUID
	var at time.Time
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT state,decided_by,decided_at FROM membership_request WHERE id=$1`, application).Scan(&state, &decidedBy, &at))
	require.Equal(t, "archived", state)
	require.Equal(t, f.admin, decidedBy, "archiving keeps who rejected the application")
	require.True(t, decidedAt.Equal(at), "archiving keeps when it was rejected")
}

func TestActorLifecycleKeptUserSignsUpAgain(t *testing.T) {
	// Serial: sets the environment for the test.
	f := newParkingDocumentFixture(t)
	capture := testkit.KratosCaptureWithMail(t)
	ctx := t.Context()
	require.NoError(t, capture.Install(ctx))
	const email = "lifecycle-kept@example.test"
	id := runtimeProviderIdentity(t, capture.AdminURL, email)
	_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at,credential_types)
 VALUES($1,'kratos',$2,'bound',now(),'{password,totp}')`, f.outsider, id.String())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES ($1,platform_id(),'users-admin'),($2,$3,'member')`, f.admin, f.outsider, f.space)
	require.NoError(t, err)

	_, err = f.pool.Exec(ctx, `UPDATE "user" SET email=$2 WHERE id=$1`, f.outsider, email)
	require.NoError(t, err)
	room, err := (&app.ConversationService{Rooms: f.store}).CreateConversation(
		app.WithActor(ctx, app.ActorContext{Requester: f.outsider, Effective: f.outsider}),
		app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{f.member}})
	require.NoError(t, err)
	var messageID uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,1,id,$2,'{"body":"private","refs":{"actors":[],"subjects":[]}}' FROM attribute_type
 WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`, room, f.outsider).Scan(&messageID))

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
		switch {
		case r.URL.Path == "/admin/oauth2/auth/sessions/login" && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path != "/admin/oauth2/auth/sessions/consent":
			http.NotFound(w, r)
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

	var parked map[string]any
	require.Empty(t, f.call(t, f.admin, parkActorWitness, map[string]any{"id": f.outsider, "mode": "KEPT"}, &parked))
	const restore = `mutation($id:UUID!){restoreActor(id:$id){id}}`
	vars := map[string]any{"id": f.outsider}
	require.Equal(t, []string{"RESTORE_NOT_AVAILABLE"}, f.call(t, f.admin, restore, vars, nil))
	var binding, oldEmail string
	var cleared bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT b.state,p.retained->>'email',
 b.credential_types IS NULL AND b.oidc_providers IS NULL FROM identity_binding b
 JOIN parked_actor p ON p.id=b.actor_id WHERE b.actor_id=$1 AND p.mode='kept'`, f.outsider).Scan(&binding, &oldEmail, &cleared))
	require.Equal(t, "deleted", binding)
	require.True(t, cleared, "a retired binding keeps none of the identity's methods")
	require.Equal(t, email, oldEmail)
	var body string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload->>'body' FROM message WHERE id=$1`, messageID).Scan(&body))
	require.Equal(t, "private", body)

	message := app.OutboxMessage{AggregateID: f.outsider}
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT kind,payload FROM outbox
 WHERE aggregate_id=$1 AND kind='identity.delete.v1'`, f.outsider).Scan(&message.Kind, &message.Payload))
	require.NoError(t, svc.outbox.handlers[app.ActorLifecycleHandlerName].Handle(ctx, message))
	_, err = provider.Identity(ctx, id)
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.Equal(t, int32(1), revocations.Load())

	require.NoError(t, runtime.initialize(ctx, f.store, provider, svc.CoreServiceActor, 5*time.Second, zaptest.NewLogger(t, zaptest.Level(zap.WarnLevel))))
	workerContext, cancelWorker := context.WithCancel(ctx)
	worker := make(chan error, 1)
	go func() { worker <- runtime.service.Run(workerContext, runtime.config.PollInterval) }()
	workerStopped := false
	stopWorker := func() {
		t.Helper()
		if workerStopped {
			return
		}
		cancelWorker()
		select {
		case err := <-worker:
			workerStopped = true // only once the worker has returned, so a later cleanup call joins it again
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Error("capture worker did not stop")
		}
	}
	t.Cleanup(stopWorker) // registered after runtime.close, so the worker stops before the runtime closes
	registered := registerParkingEmail(t, capture.PublicURL, email)
	require.NotEqual(t, id, registered)
	verifyKratosEmail(t, capture, email) // a password sign-up becomes a user when its address is verified
	var actor uuid.UUID
	require.Eventually(t, func() bool {
		err := f.pool.QueryRow(ctx, `SELECT u.id FROM "user" u JOIN identity_binding b ON b.actor_id=u.id
 WHERE u.email=$1 AND b.external_id=$2 AND b.state='bound'`, email, registered.String()).Scan(&actor)
		return err == nil
	}, 15*time.Second, 50*time.Millisecond)
	require.NotEqual(t, f.outsider, actor)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT retained->>'email' FROM parked_actor WHERE id=$1 AND mode='kept'`, f.outsider).Scan(&oldEmail))
	require.Equal(t, email, oldEmail)
	stopWorker()

	avatar, digest := uuid.New(), sha256.Sum256([]byte("scrubbed avatar"))
	_, err = f.pool.Exec(ctx, `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($2,encode($2,'hex'),1,true)),
 f AS (INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state,owner_entity_id)
  VALUES($1,entity_bucket($3),$2,'image/png',1,'avatar.png','{"format":"image/png","format_version":1,"imageWidth":1,"imageHeight":1}',$3,'attached',$3)),
 g AS (INSERT INTO gallery_item(owner_entity_id,file_id) VALUES($3,$1))
UPDATE profile SET avatar_file_id=$1 WHERE entity_id=$3`, avatar, digest[:], f.outsider)
	require.NoError(t, err)
	scrubActorForTest(t, f.store, f.admin, f.outsider)
	var avatarErased bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM file WHERE id=$1)
 AND EXISTS(SELECT FROM blob WHERE content_hash=$2 AND committed)`, avatar, digest[:]).Scan(&avatarErased))
	require.True(t, avatarErased, "SCRUB deletes the actor's gallery items and file rows; the bytes stay")
	var erased bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT NOT payload ? 'body' FROM message WHERE id=$1 AND sender_id=$2`,
		messageID, f.outsider).Scan(&erased))
	require.True(t, erased)
}

func parkAsSelf(t *testing.T, f *documentFixture, id uuid.UUID, mode string, fresh bool) fileAnswer {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"query": parkActorWitness, "variables": map[string]any{"id": id, "mode": mode}})
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: id, Effective: id, Authentication: app.SessionInfo{Fresh: fresh}})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	f.served.ServeHTTP(response, request)
	var result fileAnswer
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	return result
}

func registerParkingEmail(t *testing.T, public, email string) uuid.UUID {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	request := func(method, path, body string, into any) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, public+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, json.NewDecoder(resp.Body).Decode(into))
	}
	var flow struct{ ID uuid.UUID }
	request(http.MethodGet, "/self-service/registration/api", "", &flow)
	var registered struct{ Identity struct{ ID uuid.UUID } }
	request(http.MethodPost, "/self-service/registration?flow="+flow.ID.String(),
		fmt.Sprintf(`{"method":"password","password":%q,"traits":{"email":%q,"accepted_terms":true,"name":{"first":"New","last":"Actor"}}}`, uuid.NewString(), email), &registered)
	require.NotEqual(t, uuid.Nil, registered.Identity.ID)
	return registered.Identity.ID
}

func TestActorLifecycleUserAndOrganizationParkingModes(t *testing.T) {
	// Serial: sets the environment for the test.
	f := newParkingDocumentFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'users-admin'),($2,platform_id(),'users-admin')`, f.admin, f.outsider)
	require.NoError(t, err)

	org := uuid.New()
	_, err = f.pool.Exec(ctx, `SELECT create_organization(NULL,'Owner parking fixture',
	 p_created_by=>$1,p_id=>$2,p_account_id=>$3,p_creator_roles=>true)`, f.member, org, uuid.New())
	require.NoError(t, err)
	// The creation path gives its caller the associate and admin roles. Exercise the distinct organization owner grant.
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'owner')`, f.member, org)
	require.NoError(t, err)

	adminOrg := uuid.New()
	_, err = f.pool.Exec(ctx, `SELECT create_organization(NULL,'Admin parking fixture',
	 p_created_by=>$1,p_id=>$2,p_account_id=>$3,p_creator_roles=>false)`, f.member, adminOrg, uuid.New())
	require.NoError(t, err)

	// The organization profile offers parking through the direct actor read to its owner, never to the Users Admin.
	const profile = `query($id:UUID!){node(id:$id){... on Organization{can{privileges}}}}`
	for caller, offered := range map[uuid.UUID]bool{f.member: true, f.admin: false} {
		var result struct {
			Node struct {
				Can struct{ Privileges []string }
			}
		}
		require.Empty(t, f.call(t, caller, profile, map[string]any{"id": org}, &result))
		require.Equal(t, offered, slices.Contains(result.Node.Can.Privileges, "PARK_ACTOR_SCRUB"))
	}

	park := func(caller, target uuid.UUID, mode string) []string {
		t.Helper()
		var result map[string]any
		return f.call(t, caller, parkActorWitness, map[string]any{"id": target, "mode": mode}, &result)
	}
	assertMode := func(id uuid.UUID, mode string) {
		t.Helper()
		var actual string
		var retained bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT mode,retained<>'{}'::jsonb FROM parked_actor WHERE id=$1`, id).
			Scan(&actual, &retained))
		require.Equal(t, mode, actual)
		require.Equal(t, mode == "kept", retained)
	}
	assertLive := func(id uuid.UUID) {
		t.Helper()
		var live bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT actor_active($1)`, id).Scan(&live))
		require.True(t, live)
	}

	// Self-service always scrubs, even when the user can administer other users.
	require.Equal(t, []string{"FORBIDDEN"}, parkAsSelf(t, f, f.outsider, "KEPT", true).codes())
	assertLive(f.outsider)
	self := parkAsSelf(t, f, f.outsider, "SCRUB", true)
	require.Empty(t, self.Errors)
	require.Contains(t, string(self.Data), `"mode":"SCRUB"`)
	assertMode(f.outsider, "scrub")

	require.Equal(t, []string{"FORBIDDEN"}, park(f.member, org, "KEPT"))
	assertLive(org)
	require.Empty(t, park(f.member, org, "SCRUB"))
	assertMode(org, "scrub")

	require.Empty(t, park(f.admin, f.member, "KEPT"))
	assertMode(f.member, "kept")
	require.Empty(t, park(f.admin, f.member, "SCRUB"))
	assertMode(f.member, "scrub")

	// An organization has no kept mode, and the Users Admin no organization delete path.
	require.Equal(t, []string{"VALIDATION"}, park(f.admin, adminOrg, "KEPT"))
	require.Equal(t, []string{"FORBIDDEN"}, park(f.admin, adminOrg, "SCRUB"))
	assertLive(adminOrg)
}

// An organization is deleted by its admins and owners, by Content Full Access (DELETE) and by platform support
// (DELETE_ORGANIZATION), as the previous server allowed; another role on it is not enough.
func TestActorLifecycleOrganizationDeleters(t *testing.T) {
	f := newParkingDocumentFixture(t)
	ctx := t.Context()
	orgs := map[string]uuid.UUID{}
	for _, by := range []string{"admin", "support", "full access"} {
		orgs[by] = uuid.New()
		// The creation path gives its caller the associate and admin roles, never the owner role.
		_, err := f.pool.Exec(ctx, `SELECT create_organization(NULL,$4,
		 p_created_by=>$1,p_id=>$2,p_account_id=>$3,p_creator_roles=>true)`, f.member, orgs[by], uuid.New(), "Deleted by "+by)
		require.NoError(t, err)
	}
	offered := func(caller, org uuid.UUID) []string {
		t.Helper()
		var result struct {
			Node struct{ Can struct{ Privileges []string } }
		}
		require.Empty(t, f.call(t, caller, `query($id:UUID!){node(id:$id){... on Organization{can{privileges}}}}`,
			map[string]any{"id": org}, &result))
		return result.Node.Can.Privileges
	}
	park := func(caller, org uuid.UUID) []string {
		t.Helper()
		var result map[string]any
		return f.call(t, caller, parkActorWitness, map[string]any{"id": org, "mode": "SCRUB"}, &result)
	}
	parked := func(org uuid.UUID) bool {
		t.Helper()
		var parked bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM parked_actor WHERE id=$1 AND mode='scrub')`, org).Scan(&parked))
		return parked
	}

	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'associate')`, f.outsider, orgs["admin"])
	require.NoError(t, err)
	require.NotContains(t, offered(f.outsider, orgs["admin"]), "PARK_ACTOR_SCRUB")
	require.Equal(t, []string{"FORBIDDEN"}, park(f.outsider, orgs["admin"]))
	require.False(t, parked(orgs["admin"]))
	require.Contains(t, offered(f.member, orgs["admin"]), "PARK_ACTOR_SCRUB")
	require.Empty(t, park(f.member, orgs["admin"]))
	require.True(t, parked(orgs["admin"]))

	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'support'),($2,platform_id(),'content-full-access')`, f.outsider, f.admin)
	require.NoError(t, err)
	require.Contains(t, offered(f.outsider, orgs["support"]), "PARK_ACTOR_SCRUB")
	require.Empty(t, park(f.outsider, orgs["support"]))
	require.True(t, parked(orgs["support"]))
	require.Contains(t, offered(f.admin, orgs["full access"]), "PARK_ACTOR_SCRUB")
	require.Empty(t, park(f.admin, orgs["full access"]))
	require.True(t, parked(orgs["full access"]))
}

func TestActorLifecycleUpgradePreservesProviderDeletion(t *testing.T) {
	// Serial: sets the environment for the test.
	for _, order := range []struct {
		name                string
		deleteBeforeUpgrade bool
		commandRowGone      bool
	}{
		{"consume_after_upgrade", false, false},
		{"consume_before_upgrade", true, false},
		{"command_row_gone", false, true},
	} {
		t.Run(order.name, func(t *testing.T) {
			f := newParkingDocumentFixture(t)
			ctx := t.Context()
			external, consent := uuid.New(), uuid.New()
			_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now())`, f.outsider, external.String())
			require.NoError(t, err)
			_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, f.admin)
			require.NoError(t, err)

			var deletes, revocations, loginRevocations atomic.Int32
			provider := lifecycleProvider(t, external, consent, &deletes, &revocations, &loginRevocations)
			consumer := app.ActorLifecycleConsumer{
				CoreServiceActor: f.coreActor, Repository: f.store,
				Provider: kratos.NewClient(provider.URL, provider.URL), Hydra: hydra.NewClient(provider.URL, provider.URL),
			}
			park := func(mode string) {
				t.Helper()
				var result map[string]any
				require.Empty(t, f.call(t, f.admin, parkActorWitness, map[string]any{"id": f.outsider, "mode": mode}, &result))
			}
			readCommands := func() []app.OutboxMessage {
				t.Helper()
				rows, err := f.pool.Query(ctx, `SELECT id,kind,payload FROM outbox
 WHERE aggregate_id=$1 AND kind='identity.delete.v1' ORDER BY id`, f.outsider)
				require.NoError(t, err)
				commands, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (app.OutboxMessage, error) {
					message := app.OutboxMessage{AggregateID: f.outsider}
					err := row.Scan(&message.ID, &message.Kind, &message.Payload)
					return message, err
				})
				require.NoError(t, err)
				return commands
			}

			park("KEPT")
			kept := readCommands()
			require.Len(t, kept, 1)
			if order.deleteBeforeUpgrade {
				require.NoError(t, consumer.Handle(ctx, kept[0]))
			}
			if order.commandRowGone { // the retired binding, not the command row, carries the provider ID
				_, err := f.pool.Exec(ctx, `DELETE FROM outbox WHERE id=$1`, kept[0].ID)
				require.NoError(t, err)
			}
			park("SCRUB")
			park("SCRUB")
			commands := readCommands()
			for _, command := range commands {
				if order.deleteBeforeUpgrade && command.ID == kept[0].ID {
					continue
				}
				require.NoError(t, consumer.Handle(ctx, command))
			}
			require.Equal(t, int32(1), deletes.Load())
			require.Equal(t, int32(1), revocations.Load())
			require.Equal(t, int32(1), loginRevocations.Load())
			switch {
			case order.deleteBeforeUpgrade:
				require.Len(t, commands, 1, "completed provider deletion needs no replacement command")
			case order.commandRowGone:
				require.Len(t, commands, 1, "the scrub intent carries the deletion from the retired binding")
			default:
				require.Len(t, commands, 2, "the scrub intent carries exactly one pending deletion")
			}
		})
	}
}

// lifecycleProvider answers the provider calls of a parked actor's deletion: the identity delete, the consent
// lookup and revocation, and the login session revocation, each counted.
func lifecycleProvider(t *testing.T, external, consent uuid.UUID, deletes, revocations, loginRevocations *atomic.Int32) *httptest.Server {
	t.Helper()
	const consentPath = "/admin/oauth2/auth/sessions/consent"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/admin/identities/"+external.String():
			deletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == consentPath && r.URL.Query().Get("subject") == external.String():
			_, _ = fmt.Fprintf(w, `[{"consent_request":{"consent_request_id":%q}}]`, consent)
		case r.Method == http.MethodDelete && r.URL.Path == consentPath &&
			r.URL.Query().Get("consent_request_id") == strings.ReplaceAll(consent.String(), "-", ""):
			revocations.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/admin/oauth2/auth/sessions/login" && r.URL.Query().Get("subject") == external.String():
			loginRevocations.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)
	return provider
}

func TestActorLifecycleDoesNotWriteForHostedAccountsOrStaleSelf(t *testing.T) {
	// Serial: sets the environment for the test.
	f := newParkingDocumentFixture(t)
	ctx := t.Context()
	const park = `mutation($id:UUID!){parkActor(id:$id,mode:KEPT){id}}`
	_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2,'bound',now())`, f.outsider, uuid.NewString())
	require.NoError(t, err)
	// A refused stale self-park leaves the actor live and its session cutoff untouched.
	lifecycle := func() (kind string, parked bool, cutoff *time.Time) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (SELECT entity_type::text FROM entity WHERE id=$1),
 EXISTS(SELECT FROM parked_actor WHERE id=$1),(SELECT sessions_not_before FROM identity_binding WHERE actor_id=$1)`,
			f.outsider).Scan(&kind, &parked, &cutoff))
		return kind, parked, cutoff
	}
	kindBefore, parkedBefore, cutoffBefore := lifecycle()
	require.Equal(t, "user", kindBefore)
	require.False(t, parkedBefore)
	require.Nil(t, cutoffBefore)
	require.Equal(t, []string{"SESSION_REFRESH_REQUIRED"}, f.call(t, f.outsider, parkActorWitness, map[string]any{"id": f.outsider, "mode": "SCRUB"}, nil))
	kindAfter, parkedAfter, cutoffAfter := lifecycle()
	require.Equal(t, kindBefore, kindAfter)
	require.Equal(t, parkedBefore, parkedAfter)
	require.Equal(t, cutoffBefore, cutoffAfter)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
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
	require.Equal(t, []string{"ACCOUNT_DELETION_BLOCKED"}, f.call(t, f.member, park, map[string]any{"id": f.admin}, nil))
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

func TestActorLifecycleRetainsOrganizationVerification(t *testing.T) {
	// Serial: sets the environment for the test.
	f := newParkingDocumentFixture(t)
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
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, `mutation($id:UUID!){parkActor(id:$id,mode:KEPT){id}}`, vars, &result))
	// An organization has no kept mode; one parked kept before that keeps its verification for a later restore.
	require.NoError(t, f.store.WithActorLifecycle(app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin}),
		func(ctx context.Context, tx app.ActorLifecycleTx) error {
			state, err := tx.LifecycleState(ctx, organization, app.ParkKept)
			if err == nil {
				_, err = tx.ParkActor(ctx, organization, state, app.ParkKept, f.admin, nil)
			}
			return err
		}))
	// Its kind declares no kept mode, so no mode change reaches it: the Users Admin cannot scrub it.
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, `mutation($id:UUID!){parkActor(id:$id,mode:SCRUB){id}}`, vars, &result))
	var verifier uuid.UUID
	var recordedName string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT verified_by,retained->>'legal_name' FROM parked_actor WHERE id=$1 AND mode='kept'`, organization).
		Scan(&verifier, &recordedName))
	require.Equal(t, f.member, verifier)
	require.Equal(t, "Verification fixture", recordedName)
	require.Equal(t, []string{"RESTORE_NOT_AVAILABLE"}, f.call(t, f.admin, `mutation($id:UUID!){restoreActor(id:$id){id actorType}}`, vars, &result))
	require.NoError(t, restoreActorForTest(t, f.store, f.admin, organization))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT verified_by,legal_name FROM organization WHERE id=$1 AND verification_state='manually_verified'`, organization).
		Scan(&verifier, &recordedName))
	require.Equal(t, f.member, verifier)
	require.Equal(t, "Verification fixture", recordedName)
}

func TestActorLifecycleDoesNotRestoreBrowserSessions(t *testing.T) {
	// Serial: sets the environment for the test.
	f := newParkingDocumentFixture(t)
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
	require.Equal(t, []string{"RESTORE_NOT_AVAILABLE"}, f.call(t, f.admin, `mutation($id:UUID!){restoreActor(id:$id){id}}`, vars, &result))
	admit(existing, http.StatusUnauthorized)
	admit(cookie(f.outsider, subject, cutoff, 0), http.StatusUnauthorized)
	admit(normal, http.StatusNoContent)
	admitBearer(f.outsider, subject, &issued, http.StatusUnauthorized)
	admitBearer(f.outsider, subject, &cutoff, http.StatusUnauthorized)
	admitBearer(f.outsider, subject, nil, http.StatusUnauthorized)
	admitBearer(f.member, unparked, nil, http.StatusNoContent)
}

func TestActorLifecycleRequiresNewProviderAuthentication(t *testing.T) {
	// Serial: sets the environment for the test.
	f := newParkingDocumentFixture(t)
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
		WakeActorSyncs:     f.store.WakeActorSyncs,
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
	jar.SetCookies(first, []*http.Cookie{cookies.SessionCookie("", -1)})

	operator := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
	var cutoff time.Time
	require.NoError(t, f.store.WithIdentityWrite(operator, f.outsider, func(ctx context.Context, tx app.IdentityProjectionTx) error {
		cutoff, err = tx.CutoffPlatformSessions(ctx, created.ID)
		return err
	}))
	floor := cutoff.Unix()
	require.LessOrEqual(t, original.AuthenticatedAt, floor)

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

// Parking an organization ends the requests addressed to it: its e-mail and actor invitations are cancelled and the
// applications to it rejected, then archived, so a later registration claims none of them (legacy
// role.set.service.ts:255-273).
func TestActorLifecycleEndsRequestsAddressedToAParkedOrganization(t *testing.T) {
	f := newParkingDocumentFixture(t)
	ctx := t.Context()
	org := uuid.New()
	_, err := f.pool.Exec(ctx, `SELECT create_organization(NULL,'Inviting organization',
	 p_created_by=>$1,p_id=>$2,p_account_id=>$3,p_creator_roles=>true)`, f.member, org, uuid.New())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'owner')`, f.member, org)
	require.NoError(t, err)
	email, invite, application := uuid.New(), uuid.New(), uuid.New()
	_, err = f.pool.Exec(ctx, `SELECT create_membership_request($1,$4,'platform_invitation',NULL,$5,ARRAY['associate']::authz_credential_role[],
 NULL,NULL,NULL,$6,now(),NULL,false),create_membership_request($2,$4,'membership_invitation',$7,NULL,ARRAY['associate']::authz_credential_role[],
 NULL,NULL,NULL,$6,now(),NULL,false),create_membership_request($3,$4,'membership_application',$8,NULL,ARRAY['associate']::authz_credential_role[],
 NULL,'[]',NULL,$8,now(),NULL,NULL)`, email, invite, application, org, uuid.NewString()+"@example.test", f.member, f.outsider, f.admin)
	require.NoError(t, err)
	var parked map[string]any
	require.Empty(t, f.call(t, f.member, parkActorWitness, map[string]any{"id": org, "mode": "SCRUB"}, &parked))
	for id, state := range map[uuid.UUID]string{email: "cancelled", invite: "cancelled", application: "archived"} {
		var row, fact string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT r.state,(f.value).string_value FROM membership_request r
 JOIN entity_fact f ON f.entity_id=r.id AND f.fact_id='lifecycle_state' WHERE r.id=$1`, id).Scan(&row, &fact))
		require.Equal(t, []string{state, state}, []string{row, fact})
	}
}

// A verified address converts each claimed e-mail invitation on its own: one whose organization is parked is skipped
// with an error log and the live one still converts (legacy registration.service.ts:258-265).
func TestEmailInvitationClaimSkipsAParkedOrganizationsInvitation(t *testing.T) {
	f := newParkingDocumentFixture(t)
	ctx := t.Context()
	parked, live, email := uuid.New(), uuid.New(), uuid.NewString()+"@example.test"
	for _, org := range []uuid.UUID{parked, live} {
		_, err := f.pool.Exec(ctx, `SELECT create_organization(NULL,'Inviting organization',
	 p_created_by=>$1,p_id=>$2,p_account_id=>$3,p_creator_roles=>true)`, f.member, org, uuid.New())
		require.NoError(t, err)
	}
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'owner')`, f.member, parked)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `SELECT create_membership_request(gen_random_uuid(),o,'platform_invitation',NULL,$2,
 ARRAY['associate']::authz_credential_role[],NULL,NULL,NULL,$3,now(),NULL,false) FROM unnest($1::uuid[]) o`, []uuid.UUID{parked, live}, email, f.member)
	require.NoError(t, err)
	var parking map[string]any
	require.Empty(t, f.call(t, f.member, parkActorWitness, map[string]any{"id": parked, "mode": "SCRUB"}, &parking))
	// The parked organization's invitation stays open, as one parked before parking ended them does.
	require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `WITH open AS (UPDATE membership_request r SET state='invited' FROM entity e
 WHERE e.id=r.id AND e.parent_id=$1 RETURNING r.id) UPDATE entity_fact f SET value=ROW('string',NULL,NULL,'invited')::public.authz_scalar
 FROM open WHERE f.entity_id=open.id AND f.fact_id='lifecycle_state'`, parked)
		return err
	}))
	_, err = f.pool.Exec(ctx, `UPDATE "user" SET email=$2,email_verified=true WHERE id=$1`, f.outsider, email)
	require.NoError(t, err)
	consumer := consumers.Core(ctx, t, f.store)[app.InvitationClaimHandlerName]
	require.NoError(t, consumer.Handle(ctx, app.OutboxMessage{Kind: "identity.email_verified.v1", AggregateID: f.outsider, Payload: json.RawMessage(`{"became_verified":true}`)}))
	var converted []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(e.parent_id) FROM membership_request r JOIN entity e USING(id)
 WHERE r.actor_id=$1 AND r.kind='membership_invitation'`, f.outsider).Scan(&converted))
	require.Equal(t, []uuid.UUID{live}, converted)
}
