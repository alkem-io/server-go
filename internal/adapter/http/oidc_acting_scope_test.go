package http

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

const actingScopePrefix = "urn:alkemio:act-as:"

func TestOIDCActAsConsentRemainsClosedUntilTheCanonicalDelegationPortIsWired(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := t.Context()
	require.NoError(t, h.svc.EnsureProvisioned(ctx))
	rows, err := h.svc.Clients.OIDCClients(ctx)
	require.NoError(t, err)
	for _, row := range rows {
		if row.Client.ClientID == "element-web" {
			require.Equal(t, actingScopePrefix, row.Consent.ActAsPrefix, "the canonical declaration supplies the prefix")
		}
	}
	subject, _ := h.user("acting@example.test")
	_, err = h.identity.Linked(ctx, subject)
	require.NoError(t, err)
	client := h.storedClient("element-web")
	actor := uuid.New()
	acting := actingScopePrefix + actor.String()
	cases := [][]string{
		{acting},
		{actingScopePrefix + "not-a-uuid"},
		{actingScopePrefix},
		{actingScopePrefix + uuid.Nil.String()},
		{acting, acting},
		{acting, actingScopePrefix + uuid.New().String()},
	}
	for i, scopes := range cases {
		for _, skip := range []bool{false, true} {
			challenge := fmt.Sprintf("acting-%d-%t", i, skip)
			h.consent(challenge, app.HydraConsentRequest{Subject: subject, Client: client, Skip: skip,
				RequestedScope: append([]string{apiScope, devPrefix + "DEVICE"}, scopes...)})
			require.Equal(t, "access_denied", h.hydra.rejected[challenge].Error)
			require.NotContains(t, h.hydra.accepted, challenge)
		}
	}
	h.consent("ordinary", app.HydraConsentRequest{Subject: subject, Client: client,
		RequestedScope: []string{apiScope, devPrefix + "DEVICE"}})
	require.Equal(t, []any{apiScope, devPrefix + "DEVICE", "offline_access"}, h.hydra.accepted["ordinary"]["grant_scope"])

	h.hydra.tokens["acting-token"] = map[string]any{"active": true, "sub": subject, "client_id": client.ClientID,
		"token_use": "access_token", "scope": apiScope + " " + devPrefix + "DEVICE " + acting,
		"ext": map[string]any{app.ClaimConsentRequestID: uuid.New()}}
	_, err = h.svc.Authenticate(ctx, "acting-token")
	require.ErrorIs(t, err, app.ErrUnauthenticated, "a stored acting grant cannot bypass the missing delegation boundary")

	_, err = h.pool.Exec(ctx, `UPDATE attribute_type SET options=options-'act_as_prefix'
 WHERE namespace='oidc.consent' AND name='matrix-device'`)
	require.NoError(t, err)
	h.consent("undeclared-prefix", app.HydraConsentRequest{Subject: subject, Client: client,
		RequestedScope: []string{apiScope, devPrefix + "DEVICE", acting}})
	require.Equal(t, "access_denied", h.hydra.rejected["undeclared-prefix"].Error)
	require.NotContains(t, h.hydra.accepted, "undeclared-prefix")
}
