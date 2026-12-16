package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestDeviceGrantRefWireShape(t *testing.T) {
	ref := app.DeviceGrantRef{ClientID: "element-web", ConsentRequestID: uuid.MustParse("2b9fd606-27d7-48d1-bf70-0e9b60b7fbe6")}
	raw, err := json.Marshal(ref)
	require.NoError(t, err)
	require.JSONEq(t, `{"client_id":"element-web","consent_request_id":"2b9fd606-27d7-48d1-bf70-0e9b60b7fbe6"}`, string(raw),
		"device grant reference uses a closed snake_case object and canonical UUID text")
	var back app.DeviceGrantRef
	require.NoError(t, json.Unmarshal(raw, &back))
	require.Equal(t, ref, back)
}

type deviceConsentFaults struct {
	app.HydraAdmin
	app.DeviceGrantWriter
	request  app.HydraConsentRequest
	failAt   string
	err      error
	calls    []string
	claimed  app.DeviceGrant
	promoted app.DeviceGrant
	accept   app.HydraConsentAccept
}

func (f *deviceConsentFaults) ConsentRequest(context.Context, string) (*app.HydraConsentRequest, error) {
	return &f.request, nil
}

func (f *deviceConsentFaults) ClaimDeviceGrant(_ context.Context, g app.DeviceGrant) (app.DeviceGrantState, error) {
	f.calls = append(f.calls, "claim")
	f.claimed = g
	if f.failAt == "claim" {
		return "", f.err
	}
	return app.DeviceGrantClaiming, nil
}

func (f *deviceConsentFaults) AcceptConsent(_ context.Context, _ string, accept app.HydraConsentAccept) (string, error) {
	f.calls = append(f.calls, "accept")
	f.accept = accept
	if f.failAt == "accept" {
		return "", f.err
	}
	return "https://hydra.test/accepted", nil
}

func (f *deviceConsentFaults) PromoteDeviceGrant(_ context.Context, g app.DeviceGrant) error {
	f.calls = append(f.calls, "promote")
	f.promoted = g
	return f.err
}

func TestDeviceConsentClaimsAndNeverPromotes(t *testing.T) {
	ctx := context.Background()
	pool := testkit.RegistryDatabase(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	subject := uuid.New()
	seed := &user.User{Email: uuid.NewString() + "@example.test", FirstName: "Ada", LastName: "Lovelace", KratosIdentityID: &subject}
	_, err = testkit.SeedUserGraph(ctx, pool, seed, "Ada Lovelace")
	require.NoError(t, err)
	lookups := postgres.NewIdentityLookups(pgscope.NewIdentityQueries(pgscope.New(pool)), store)
	linked := app.NewLinkedIdentityService(lookups)
	actor, err := linked.Linked(ctx, subject)
	require.NoError(t, err)
	clients := store.OIDCClients(map[string]string{
		"public_origin": "http://core.test", "synapse_public_url": "http://synapse.test",
		"synapse_client_secret": "secret", "element_web_origin": "http://element.test",
	})
	rows, err := clients.OIDCClients(ctx)
	require.NoError(t, err)
	i := slices.IndexFunc(rows, func(r app.OIDCClientRow) bool { return r.Client.ClientID == "element-web" })
	require.NotEqual(t, -1, i)
	row := rows[i]
	client := row.Client
	client.Metadata = map[string]any{"alkemio_client_policy": row.PolicyRef}
	// The device a consent claims becomes live only at the code exchange (the token hook), never at consent.
	for _, stage := range []string{"claim", "accept", ""} {
		t.Run("fail at "+stage, func(t *testing.T) {
			fault := errors.New("device consent dependency unavailable")
			f := &deviceConsentFaults{failAt: stage, err: fault, request: app.HydraConsentRequest{
				Subject: subject, ConsentRequestID: uuid.New(), Client: client,
				RequestedScope: append(slices.Clone(row.Consent.Scopes), row.Consent.DevicePrefix+"DEVICE"),
			}}
			if stage == "" {
				f.err = nil
			}
			svc := &app.OIDCProvider{Hydra: f, Devices: f, Identity: linked, Clients: clients}
			redirect, err := svc.Consent(ctx, "challenge", false)
			order := []string{"claim", "accept"}
			if stage == "" {
				require.NoError(t, err)
				require.Equal(t, "https://hydra.test/accepted", redirect)
				require.Equal(t, order, f.calls, "consent claims and accepts; nothing is promoted")
			} else {
				require.ErrorIs(t, err, fault)
				require.Empty(t, redirect, "no successful redirect escapes a failed consent write")
				require.Equal(t, order[:slices.Index(order, stage)+1], f.calls)
			}
			require.Equal(t, actor, f.claimed.RequesterID)
			require.Equal(t, actor, f.claimed.EffectiveID)
			require.Equal(t, subject, f.claimed.Subject)
			if stage != "claim" {
				require.Equal(t, f.request.ConsentRequestID, f.accept.Session.AccessToken[app.ClaimConsentRequestID],
					"the provider receives a typed consent request UUID")
			}
		})
	}
	// The authorization-code exchange makes exactly the family the consent claimed live; a revoked or foreign family,
	// or an exchange without its family, is denied.
	exchange := func(family any, scopes []string) *app.HydraHookRequest {
		in := &app.HydraHookRequest{}
		in.Request.ClientID, in.Request.GrantTypes, in.Request.RequestedScopes = client.ClientID, []string{"authorization_code"}, scopes
		in.Session.IDToken.Subject = subject
		in.Session.Extra = app.HydraClaims{app.ClaimConsentRequestID: family}
		return in
	}
	family := uuid.New()
	// What Hydra hands the hook at the code exchange: the authorization's requested scopes (granted ones come after).
	granted := append(slices.Clone(row.Consent.Scopes), row.Consent.DevicePrefix+"DEVICE")
	t.Run("exchange promotes the claimed family", func(t *testing.T) {
		f := &deviceConsentFaults{}
		svc := &app.OIDCProvider{Hydra: f, Devices: f, Identity: linked, Clients: clients}
		out, err := svc.Hook(ctx, exchange(family.String(), granted))
		require.NoError(t, err)
		require.Nil(t, out)
		require.Equal(t, []string{"promote"}, f.calls)
		require.Equal(t, app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: client.ClientID, ConsentRequestID: family},
			RequesterID: actor, EffectiveID: actor, DeviceID: "DEVICE"}, f.promoted)
	})
	t.Run("a revoked or foreign family denies the exchange", func(t *testing.T) {
		f := &deviceConsentFaults{err: domain.ErrConflict}
		svc := &app.OIDCProvider{Hydra: f, Devices: f, Identity: linked, Clients: clients}
		_, err := svc.Hook(ctx, exchange(family.String(), granted))
		require.ErrorIs(t, err, app.ErrTokenDenied)
	})
	t.Run("an exchange without its family or device is denied", func(t *testing.T) {
		for _, in := range []*app.HydraHookRequest{exchange(nil, granted), exchange(family.String(), row.Consent.Scopes)} {
			f := &deviceConsentFaults{}
			svc := &app.OIDCProvider{Hydra: f, Devices: f, Identity: linked, Clients: clients}
			_, err := svc.Hook(ctx, in)
			require.ErrorIs(t, err, app.ErrTokenDenied)
			require.Empty(t, f.calls, "nothing is promoted")
		}
	})
}
