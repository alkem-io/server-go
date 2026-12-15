package http

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func (h *oidcHarness) claimAfterLostConsentReply(ctx context.Context, challenge, clientID string, subject uuid.UUID, device string) app.DeviceGrant {
	h.t.Helper()
	family := uuid.New()
	cr := app.HydraConsentRequest{ConsentRequestID: family, Subject: subject,
		Client: h.storedClient(clientID), RequestedScope: []string{apiScope, devPrefix + device}}
	h.hydra.consents[challenge] = cr
	h.hydra.mu.Lock()
	h.hydra.loseConsentReply = true
	h.hydra.mu.Unlock()
	var res oidcResult
	if strings.HasPrefix(clientID, "matrix-") { // a registered client: the user continues on the consent screen
		res = h.confirmConsent(challenge, cr, "continue")
	} else {
		res = h.do(http.MethodGet, "/api/oidc/consent?consent_challenge="+challenge, "", nil)
	}
	require.Equal(h.t, http.StatusServiceUnavailable, res.status)
	require.Contains(h.t, h.hydra.accepted, challenge, "Hydra accepted, but core received no successful reply")
	actor, err := h.svc.Identity.Linked(ctx, subject)
	require.NoError(h.t, err)
	grant, err := h.store.DeviceGrants().DeviceGrant(h.deviceContext(ctx), actor, device)
	require.NoError(h.t, err)
	require.Equal(h.t, app.DeviceGrantClaiming, grant.State)
	h.hydra.family(subject, family)
	return *grant
}

func TestOIDCFreshLoginRetiresOnlyItsSubjectsClaimingClientFamiliesBeforeAccept(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := context.Background()
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	registered, err := h.svc.Register(ctx, elementXRegistration())
	require.NoError(t, err)
	subject, cookie := h.user("claiming@example.test")
	actor, err := h.identity.Linked(ctx, subject)
	require.NoError(t, err)
	otherSubject, _ := h.user("another@example.test")
	_, err = h.identity.Linked(ctx, otherSubject)
	require.NoError(t, err)
	client := h.storedClient("element-web")
	liveFamily := uuid.New()
	h.consent("live", app.HydraConsentRequest{ConsentRequestID: liveFamily, Subject: subject, Client: client,
		RequestedScope: []string{apiScope, devPrefix + "LIVE"}})
	require.Equal(t, http.StatusNoContent, h.hook("element-web", "authorization_code", subject, nil,
		[]string{apiScope, devPrefix + "LIVE"}, []string{matrixAud}, liveFamily).status)
	h.hydra.family(subject, liveFamily)
	stale := []app.DeviceGrant{
		h.claimAfterLostConsentReply(ctx, "pending-one", "element-web", subject, "STALE_1"),
		h.claimAfterLostConsentReply(ctx, "pending-two", "element-web", subject, "STALE_2"),
	}
	otherClient := h.claimAfterLostConsentReply(ctx, "other-client", registered.ClientID, subject, "OTHER_CLIENT")
	otherUser := h.claimAfterLostConsentReply(ctx, "other-subject", "element-web", otherSubject, "OTHER_SUBJECT")

	h.hydra.logins["no-session"] = app.HydraLoginRequest{Client: client}
	require.Equal(t, http.StatusFound, h.do(http.MethodGet, "/api/oidc/login?login_challenge=no-session", "", nil).status)
	require.NotContains(t, h.hydra.accepted, "no-session")
	h.hydra.logins["remembered"] = app.HydraLoginRequest{Skip: true, Subject: &subject, Client: client}
	require.Equal(t, http.StatusFound, h.do(http.MethodGet, "/api/oidc/login?login_challenge=remembered", cookie, nil).status)
	require.Empty(t, h.hydra.deleted, "an unauthenticated attempt or remembered login retires nothing")

	var atAccept []app.DeviceGrantState
	var observationErr error
	h.hydra.mu.Lock()
	h.hydra.beforeLoginAccept = func(ctx context.Context) {
		for _, grant := range stale {
			row, err := h.store.DeviceGrants().DeviceGrant(h.deviceContext(ctx), grant.EffectiveID, grant.DeviceID)
			if err != nil {
				observationErr = err
				return
			}
			atAccept = append(atAccept, row.State)
		}
	}
	h.hydra.mu.Unlock()
	h.hydra.logins["fresh"] = app.HydraLoginRequest{Client: client}
	require.Equal(t, http.StatusFound, h.do(http.MethodGet, "/api/oidc/login?login_challenge=fresh", cookie, nil).status)
	h.hydra.mu.Lock()
	states := append([]app.DeviceGrantState(nil), atAccept...)
	deleted := append([]string(nil), h.hydra.deleted...)
	observedErr := observationErr
	h.hydra.mu.Unlock()
	require.NoError(t, observedErr)
	require.Equal(t, []app.DeviceGrantState{app.DeviceGrantRevoked, app.DeviceGrantRevoked}, states,
		"every stale family is durably revoked before Hydra accepts the new login")
	wantDeleted := make([]string, 0, len(stale))
	for _, grant := range stale {
		wantDeleted = append(wantDeleted, hex.EncodeToString(grant.ConsentRequestID[:]))
		require.False(t, h.hydra.listed(subject, grant.ConsentRequestID))
	}
	require.ElementsMatch(t, wantDeleted, deleted)
	for _, grant := range []app.DeviceGrant{otherClient, otherUser, {
		DeviceGrantRef: app.DeviceGrantRef{ClientID: "element-web", ConsentRequestID: liveFamily},
		EffectiveID:    actor, Subject: subject, DeviceID: "LIVE", State: app.DeviceGrantLive,
	}} {
		row, err := h.store.DeviceGrants().DeviceGrant(h.deviceContext(ctx), grant.EffectiveID, grant.DeviceID)
		require.NoError(t, err)
		require.Equal(t, grant.State, row.State)
		require.True(t, h.hydra.listed(grant.Subject, grant.ConsentRequestID))
	}
}

type failingClaimingRevocation struct{ app.DeviceGrantWriter }

func (*failingClaimingRevocation) MarkDeviceGrantRevoked(context.Context, app.DeviceGrant) error {
	return errors.New("device state store unavailable")
}

func TestOIDCFreshLoginRefusesUnconfirmedClaimingRetirementAndRetries(t *testing.T) {
	for _, failure := range []string{"delete refused", "still listed", "list unavailable", "state write failed", "store unavailable", "missing client"} {
		t.Run(failure, func(t *testing.T) {
			h := newOIDCHarness(t)
			ctx := context.Background()
			require.NoError(t, h.svc.EnsureProvisioned(ctx))
			subject, cookie := h.user("retry@example.test")
			_, err := h.identity.Linked(ctx, subject)
			require.NoError(t, err)
			grant := h.claimAfterLostConsentReply(ctx, "pending", "element-web", subject, "PENDING")
			client := h.storedClient("element-web")
			h.hydra.logins["fresh"] = app.HydraLoginRequest{Client: client}
			switch failure {
			case "delete refused":
				h.hydra.deleteErr = true
			case "still listed":
				h.hydra.stuck = true
			case "list unavailable":
				h.hydra.listErr = true
			case "state write failed":
				h.svc.Devices = &failingClaimingRevocation{h.svc.Devices}
			case "store unavailable":
				h.pool.Close()
			case "missing client":
				h.hydra.logins["fresh"] = app.HydraLoginRequest{}
			}
			res := h.do(http.MethodGet, "/api/oidc/login?login_challenge=fresh", cookie, nil)
			if failure == "missing client" {
				require.Equal(t, http.StatusFound, res.status)
				require.Equal(t, "https://hydra.test/login/reject?fresh", res.header.Get("Location"))
				require.Equal(t, "access_denied", h.hydra.rejected["fresh"].Error)
				require.Empty(t, h.hydra.deleted)
			} else {
				require.Equal(t, http.StatusServiceUnavailable, res.status)
				require.Empty(t, res.header.Get("Location"))
			}
			require.NotContains(t, h.hydra.accepted, "fresh")
			if failure == "store unavailable" {
				require.Empty(t, h.hydra.deleted)
				return
			}
			row, err := h.store.DeviceGrants().DeviceGrant(h.deviceContext(ctx), grant.EffectiveID, grant.DeviceID)
			require.NoError(t, err)
			require.Equal(t, app.DeviceGrantClaiming, row.State, "an unconfirmed retirement cannot advance the core state")
			h.hydra.deleteErr, h.hydra.stuck, h.hydra.listErr = false, false, false
			h.svc.Devices = h.store.DeviceGrants()
			h.hydra.logins["fresh"] = app.HydraLoginRequest{Client: client}
			require.Equal(t, http.StatusFound, h.do(http.MethodGet, "/api/oidc/login?login_challenge=fresh", cookie, nil).status)
			row, err = h.store.DeviceGrants().DeviceGrant(h.deviceContext(ctx), grant.EffectiveID, grant.DeviceID)
			require.NoError(t, err)
			require.Equal(t, app.DeviceGrantRevoked, row.State)
		})
	}
}

func (h *oidcHarness) deviceContext(ctx context.Context) context.Context {
	actor := h.coreActor
	return app.WithActor(app.WithServiceCaller(ctx), app.ActorContext{Requester: actor, Effective: actor})
}

func TestOIDCFreshLoginRefusesMissingIdentityServiceBeforeRetirement(t *testing.T) {
	h := newOIDCHarness(t)
	require.NoError(t, h.svc.EnsureProvisioned(t.Context()))
	_, cookie := h.user("missing-identity-service@example.test")
	h.hydra.logins["fresh"] = app.HydraLoginRequest{Client: h.storedClient("element-web")}
	h.svc.Identity = nil
	response := h.do(http.MethodGet, "/api/oidc/login?login_challenge=fresh", cookie, nil)
	require.Equal(t, http.StatusFound, response.status)
	require.Equal(t, "https://hydra.test/login/reject?fresh", response.header.Get("Location"))
	require.Equal(t, "access_denied", h.hydra.rejected["fresh"].Error)
	require.Equal(t, "device client unavailable", h.hydra.rejected["fresh"].Description)
	require.NotContains(t, h.hydra.accepted, "fresh")
	require.Empty(t, h.hydra.deleted)
}

// grantOf reads what Hydra granted at consent: the scopes and audience the token hook receives on refresh.
func (h *oidcHarness) grantOf(challenge string) (scopes, audience []string) {
	h.t.Helper()
	accepted := h.hydra.accepted[challenge]
	require.NotNil(h.t, accepted, "consent %s was accepted", challenge)
	for _, v := range accepted["grant_scope"].([]any) {
		scopes = append(scopes, v.(string))
	}
	for _, v := range accepted["grant_access_token_audience"].([]any) {
		audience = append(audience, v.(string))
	}
	return scopes, audience
}

func (h *oidcHarness) liveDevices(ctx context.Context, subject, actor uuid.UUID) []string {
	h.t.Helper()
	ids, err := h.store.LiveMatrixDeviceIDs(app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor, KratosID: subject}))
	require.NoError(h.t, err)
	return ids
}

func TestOIDCDeviceIsLiveAndListedOnlyAfterTheCodeExchange(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := context.Background()
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	registered, err := h.svc.Register(ctx, elementXRegistration())
	require.NoError(t, err)
	subject, _ := h.user("exchange@example.test")
	actor, err := h.identity.Linked(ctx, subject)
	require.NoError(t, err)
	client := h.storedClient(registered.ClientID)
	signIn := func(challenge, device string) (uuid.UUID, []string, []string) {
		t.Helper()
		family, requested := uuid.New(), []string{apiScope, devPrefix + device}
		res := h.confirmConsent(challenge, app.HydraConsentRequest{ConsentRequestID: family, Subject: subject, Client: client,
			RequestedScope: requested}, "continue")
		require.Equal(t, http.StatusFound, res.status, string(res.body))
		return family, requested, []string{matrixAud}
	}
	state := func(device string) app.DeviceGrantState {
		t.Helper()
		grant, err := h.store.DeviceGrants().DeviceGrant(h.deviceContext(ctx), actor, device)
		require.NoError(t, err)
		return grant.State
	}

	signIn("abandoned", "ABANDONED") // Continue pressed; the app never exchanges the code
	require.Equal(t, app.DeviceGrantClaiming, state("ABANDONED"))
	require.Empty(t, h.liveDevices(ctx, subject, actor), "an abandoned sign-in lists no device")

	family, scopes, audience := signIn("completed", "COMPLETED")
	require.Empty(t, h.liveDevices(ctx, subject, actor), "nothing is listed before the exchange")
	exchange := func() int {
		return h.hook(registered.ClientID, "authorization_code", subject, nil, scopes, audience, family).status
	}
	granted, _ := h.grantOf("completed")
	require.Equal(t, http.StatusNoContent, exchange())
	require.Equal(t, app.DeviceGrantLive, state("COMPLETED"))
	require.Equal(t, []string{"COMPLETED"}, h.liveDevices(ctx, subject, actor), "only the completed sign-in is listed")
	require.Equal(t, http.StatusNoContent, exchange(), "a repeated exchange leaves the live family as it is")
	require.Equal(t, http.StatusNoContent, h.hook(registered.ClientID, "refresh_token", subject, nil, granted, audience).status,
		"refresh is unchanged")
	require.Equal(t, app.DeviceGrantClaiming, state("ABANDONED"))

	grant, err := h.store.DeviceGrants().DeviceGrant(h.deviceContext(ctx), actor, "COMPLETED")
	require.NoError(t, err)
	require.NoError(t, h.store.DeviceGrants().MarkDeviceGrantRevoked(h.deviceContext(ctx), *grant))
	require.Equal(t, http.StatusForbidden, exchange(), "a revoked family is never made live again")
	require.Empty(t, h.liveDevices(ctx, subject, actor))
}

// Registered clients share one client id per app version, so the same user signing in with the same app on two
// devices is the same subject and client: a second fresh sign-in, started before the first one's code is exchanged,
// retires the first claim, and the first exchange is then denied. The second device signs in normally.
func TestOIDCSecondFreshSignInOfTheSameAppRetiresAnUnexchangedClaim(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := context.Background()
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	registered, err := h.svc.Register(ctx, elementXRegistration())
	require.NoError(t, err)
	subject, cookie := h.user("two-devices@example.test")
	actor, err := h.identity.Linked(ctx, subject)
	require.NoError(t, err)
	client := h.storedClient(registered.ClientID)
	consent := func(challenge, device string) (uuid.UUID, []string, []string) {
		t.Helper()
		family, requested := uuid.New(), []string{apiScope, devPrefix + device}
		res := h.confirmConsent(challenge, app.HydraConsentRequest{ConsentRequestID: family, Subject: subject, Client: client,
			RequestedScope: requested}, "continue")
		require.Equal(t, http.StatusFound, res.status, string(res.body))
		h.hydra.family(subject, family)
		return family, requested, []string{matrixAud}
	}

	firstFamily, firstScopes, firstAudience := consent("first-phone", "PHONE_ONE")
	h.hydra.logins["second-phone-login"] = app.HydraLoginRequest{Client: client}
	require.Equal(t, http.StatusFound, h.do(http.MethodGet, "/api/oidc/login?login_challenge=second-phone-login", cookie, nil).status)
	secondFamily, secondScopes, secondAudience := consent("second-phone", "PHONE_TWO")

	require.Equal(t, http.StatusForbidden,
		h.hook(registered.ClientID, "authorization_code", subject, nil, firstScopes, firstAudience, firstFamily).status,
		"the first phone's exchange, after the second fresh sign-in, is denied")
	require.Equal(t, http.StatusNoContent,
		h.hook(registered.ClientID, "authorization_code", subject, nil, secondScopes, secondAudience, secondFamily).status)
	require.Equal(t, []string{"PHONE_TWO"}, h.liveDevices(ctx, subject, actor))
}
