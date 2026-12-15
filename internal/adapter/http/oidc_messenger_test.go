package http

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// The Alkemio Messenger signs in once for the Matrix client API and GraphQL: a provisioned public client whose device
// grant carries the actor claims GraphQL admits, confirmed by the user on every sign-in.
func TestOIDCMessengerOneSignInServesMatrixAndGraphQL(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := context.Background()
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	client := h.storedClient("alkemio-messenger")
	require.Equal(t, "Alkemio Messenger", client.ClientName)
	require.Equal(t, "https://alkem.io", client.ClientURI)
	require.Equal(t, "none", client.TokenEndpointAuthMethod, "a public client: PKCE, no secret")
	require.ElementsMatch(t, []string{"io.alkem.messenger:/callback", "http://127.0.0.1/callback"}, client.RedirectURIs)
	require.ElementsMatch(t, []string{matrixAud, "alkemio-web"}, client.Audience)
	require.ElementsMatch(t, []string{"authorization_code", "refresh_token"}, client.GrantTypes)
	subject, cookie := h.user("messenger@example.test")
	actor, err := h.identity.Linked(ctx, subject)
	require.NoError(t, err)

	h.hydra.logins["login"] = app.HydraLoginRequest{Client: client}
	require.Equal(t, http.StatusFound, h.do(http.MethodGet, "/api/oidc/login?login_challenge=login", cookie, nil).status)
	require.Equal(t, subject.String(), h.hydra.accepted["login"]["subject"])

	family, requested := uuid.New(), []string{apiScope, devPrefix + "MSGR1"}
	res := h.confirmConsent("consent", app.HydraConsentRequest{ConsentRequestID: family, Subject: subject, Client: client,
		RequestedScope: requested, ACR: "aal2"}, "continue")
	require.Equal(t, http.StatusFound, res.status, string(res.body))
	accepted := h.hydra.accepted["consent"]
	require.Equal(t, false, accepted["remember"], "confirmed on every sign-in, never remembered")
	scopes, audience := h.grantOf("consent")
	require.ElementsMatch(t, []string{apiScope, devPrefix + "MSGR1", "offline_access"}, scopes)
	require.ElementsMatch(t, []string{matrixAud, "alkemio-web"}, audience)
	access := accepted["session"].(map[string]any)["access_token"].(map[string]any)
	require.Equal(t, map[string]any{"alkemio_actor_id": actor.String(), "email": "messenger@example.test", "email_verified": true,
		"display_name": "Ada Lovelace", "identity_id": subject.String(), app.ClaimACR: "aal2", app.ClaimConsentRequestID: family.String()}, access)

	require.Equal(t, http.StatusNoContent, h.hook("alkemio-messenger", "authorization_code", subject, &actor, requested, audience, family).status)
	require.Equal(t, []string{"MSGR1"}, h.liveDevices(ctx, subject, actor), "the exchange makes the device live")
	h.hydra.tokens["AT"] = map[string]any{"active": true, "sub": subject.String(), "client_id": "alkemio-messenger", "token_use": "access_token",
		"scope": strings.Join(scopes, " "), "ext": map[string]any{app.ClaimConsentRequestID: family.String()}}
	p, err := h.svc.Authenticate(ctx, "AT")
	require.NoError(t, err)
	require.Equal(t, app.MatrixPrincipal{RequesterID: actor, EffectiveID: actor, DeviceID: "MSGR1", ClientID: "alkemio-messenger",
		Subject: subject, ConsentRequestID: family}, *p)

	require.Equal(t, http.StatusNoContent, h.hook("alkemio-messenger", "refresh_token", subject, &actor, scopes, audience, family).status)
	stale := uuid.New() // the token's actor claim predates a changed binding: the refresh rebuilds the claims
	rebuilt := h.hook("alkemio-messenger", "refresh_token", subject, &stale, scopes, audience, family)
	require.Equal(t, http.StatusOK, rebuilt.status, string(rebuilt.body))
	var out map[string]map[string]map[string]any
	require.NoError(t, json.Unmarshal(rebuilt.body, &out))
	require.Equal(t, actor.String(), out["session"]["access_token"][app.ClaimActorID])
	require.Equal(t, family.String(), out["session"]["access_token"][app.ClaimConsentRequestID], "Matrix authentication keeps its family")
	require.NotContains(t, out["session"]["id_token"], app.ClaimConsentRequestID)

	cancelled := h.confirmConsent("cancel", app.HydraConsentRequest{Subject: subject, Client: client, RequestedScope: []string{apiScope, devPrefix + "MSGR2"}}, "cancel")
	require.Equal(t, http.StatusFound, cancelled.status)
	require.Equal(t, "access_denied", h.hydra.rejected["cancel"].Error)
	for name, extra := range map[string]string{"openid": "openid", "act-as": "urn:alkemio:act-as:" + actor.String(), "offline": "offline_access"} {
		h.confirmConsent(name, app.HydraConsentRequest{Subject: subject, Client: client, RequestedScope: []string{apiScope, devPrefix + "MSGR3", extra}}, "continue")
		require.Equal(t, "access_denied", h.hydra.rejected[name].Error, name)
	}
	require.Equal(t, []string{"MSGR1"}, h.liveDevices(ctx, subject, actor), "a cancelled or refused sign-in claims no device")
}
