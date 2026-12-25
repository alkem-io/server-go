package http

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// captureAtSignIn gives the provider the capture writer the core process wires; no capture loop runs in these tests.
func (h *oidcHarness) captureAtSignIn() *app.IdentityCaptureService {
	kc := kratos.NewClient(h.kratos.srv.URL, h.kratos.srv.URL)
	capture := &app.IdentityCaptureService{Repository: h.store, Identities: kc, Logger: zaptest.NewLogger(h.t),
		Registration: app.IdentityProvisioner{Repository: h.store, Provider: kc, Timeout: 10 * time.Second, CoreServiceActor: h.coreActor}}
	h.svc.Capture = capture
	return capture
}

// signIn answers one web-client login challenge for the session and returns the statements it ran.
func (h *oidcHarness) signIn(challenge, cookie string) int {
	h.t.Helper()
	h.hydra.logins[challenge] = app.HydraLoginRequest{Client: h.storedClient("alkemio-web-go")}
	stats := new(app.SQLStats)
	_, err := h.svc.Login(app.WithSQLStats(h.t.Context(), stats), challenge, "ory_kratos_session="+cookie)
	require.NoError(h.t, err)
	count, _ := stats.Snapshot()
	return count
}

func (h *oidcHarness) identityRows(id uuid.UUID) (bindings, users int, verified bool) {
	h.t.Helper()
	require.NoError(h.t, h.pool.QueryRow(h.t.Context(), `SELECT
	  (SELECT count(*) FROM identity_binding WHERE provider='kratos' AND external_id=$1::text),
	  (SELECT count(*) FROM "user" WHERE lower(email)=lower($2)),
	  COALESCE((SELECT u.email_verified FROM identity_binding b JOIN "user" u ON u.id=b.actor_id WHERE b.provider='kratos' AND b.external_id=$1::text),false)`,
		id, h.kratos.email[id]).Scan(&bindings, &users, &verified))
	return bindings, users, verified
}

func TestOIDCFirstSignInCapturesTheNewlyVerifiedIdentity(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(t.Context()))
	id, cookie := h.unboundUser("first@example.test")

	h.signIn("L0", cookie)
	require.Equal(t, "subject has no linked actor", h.hydra.rejected["L0"].Description, "without the sign-in capture the user waits for the loop")

	h.captureAtSignIn()
	first := h.signIn("L1", cookie)
	require.Equal(t, id.String(), h.hydra.accepted["L1"]["subject"], "accepted at the first attempt")
	bindings, users, verified := h.identityRows(id)
	require.Equal(t, [3]any{1, 1, true}, [3]any{bindings, users, verified})

	again := h.signIn("L2", cookie)
	require.Equal(t, id.String(), h.hydra.accepted["L2"]["subject"])
	t.Logf("first sign-in SQL=%d, linked sign-in SQL=%d", first, again)
	require.Less(t, again, first)
}

func TestOIDCLinkedCurrentSignInRunsNoAddedStatement(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(t.Context()))
	id, cookie := h.user("linked@example.test")
	_, err := h.pool.Exec(t.Context(), `UPDATE "user" SET email_verified=true WHERE lower(email)='linked@example.test'`)
	require.NoError(t, err)

	readOnly := h.signIn("L1", cookie)
	h.captureAtSignIn()
	withCapture := h.signIn("L2", cookie)
	require.Equal(t, id.String(), h.hydra.accepted["L2"]["subject"])
	t.Logf("linked current sign-in SQL: read-only=%d, with sign-in capture=%d", readOnly, withCapture)
	require.Equal(t, readOnly, withCapture, "a linked identity with a current address keeps today's statements")
	require.Equal(t, linkedSignInStatements, withCapture)
}

// linkedSignInStatements is a linked, current web sign-in: the client declaration and the admission statement that also
// reads the address the sign-in compares.
const linkedSignInStatements = 2

func TestOIDCSignInRefreshesAStaleVerifiedAddress(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(t.Context()))
	capture := h.captureAtSignIn()
	id, cookie := h.unboundUser("stale@example.test")
	h.kratos.pending[id] = true
	require.NoError(t, capture.Registration.Provision(t.Context(), id), "the loop provisioned the registration before verification")
	_, _, verified := h.identityRows(id)
	require.False(t, verified)

	h.kratos.pending[id] = false
	stale := h.signIn("L1", cookie)
	require.Equal(t, id.String(), h.hydra.accepted["L1"]["subject"])
	bindings, users, verified := h.identityRows(id)
	require.Equal(t, [3]any{1, 1, true}, [3]any{bindings, users, verified})
	t.Logf("stale-address sign-in SQL=%d", stale)
}

func TestOIDCSignInRacingTheCaptureLeavesOneActor(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(t.Context()))
	capture := h.captureAtSignIn()
	client := h.storedClient("alkemio-web-go")
	for i := range 8 {
		id, cookie := h.unboundUser(uuid.NewString() + "@example.test")
		challenge := "race-" + id.String()
		h.hydra.logins[challenge] = app.HydraLoginRequest{Client: client}
		var wg sync.WaitGroup
		start := make(chan struct{})
		var loopErr, loginErr error
		wg.Go(func() { <-start; loopErr = capture.Registration.Provision(t.Context(), id) })
		wg.Go(func() { <-start; _, loginErr = h.svc.Login(t.Context(), challenge, "ory_kratos_session="+cookie) })
		close(start)
		wg.Wait()
		require.NoError(t, loopErr, i)
		require.NoError(t, loginErr, i)
		require.Equal(t, id.String(), h.hydra.accepted[challenge]["subject"], i)
		bindings, users, verified := h.identityRows(id)
		require.Equal(t, [3]any{1, 1, true}, [3]any{bindings, users, verified}, i)
	}
}

func TestOIDCDomainJoinRightAfterVerificationAndSignIn(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(t.Context()))
	capture := h.captureAtSignIn()
	core := app.WithActor(t.Context(), app.ActorContext{Requester: h.coreActor, Effective: h.coreActor})
	handle := "org-" + uuid.NewString()
	org, _, err := (app.Creation{Repo: h.store}).CreateOrganization(core, entity.PlatformID, h.coreActor, &handle, app.CreationProfile{Name: "Domain org"})
	require.NoError(t, err)
	_, err = h.pool.Exec(t.Context(), `UPDATE organization SET domain='joiners.test', verification_state='verification_pending' WHERE id=$1`, org)
	require.NoError(t, err)
	_, err = h.pool.Exec(t.Context(), `UPDATE organization SET verification_state='manually_verified' WHERE id=$1`, org)
	require.NoError(t, err)
	_, err = h.pool.Exec(t.Context(), `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
	 SELECT $1,id,'{"allow_domain_join":true}',$2 FROM attribute_type WHERE namespace='core' AND name='org_settings'`, org, h.coreActor)
	require.NoError(t, err)
	id, cookie := h.unboundUser("new@joiners.test")
	h.kratos.pending[id] = true
	require.NoError(t, capture.Registration.Provision(t.Context(), id))
	_, err = h.identity.Linked(t.Context(), id)
	require.ErrorIs(t, err, domain.ErrNotFound, "an unverified password sign-up is not a user yet")

	h.kratos.pending[id] = false
	h.signIn("L1", cookie)
	require.Equal(t, id.String(), h.hydra.accepted["L1"]["subject"])
	actor, err := h.identity.Linked(t.Context(), id)
	require.NoError(t, err, "the first sign-in after verification creates the user")
	membership := &app.MembershipService{Repo: h.store}
	as := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	require.NoError(t, membership.Join(as, actor, org, true))
	var associates int
	require.NoError(t, h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM credential WHERE actor_id=$1 AND role::text='associate' AND resource_id=$2`, actor, org).Scan(&associates))
	require.Equal(t, 1, associates)
}
