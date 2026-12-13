package app_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/identity"
)

type existingIdentityLookup struct {
	actor    uuid.UUID
	err      error
	contexts []app.ActorContext
}

func (*existingIdentityLookup) AdmitActor(context.Context, uuid.UUID, *uuid.UUID, bool) ([]app.SecondFactorSetting, error) {
	return nil, nil
}

func (*existingIdentityLookup) FindByEmail(context.Context, string) (*user.User, error) {
	return nil, errors.New("email linking is outside existing-account login")
}

func (p *existingIdentityLookup) LinkedActor(ctx context.Context, _ uuid.UUID) (uuid.UUID, error) {
	a := app.ActorFrom(ctx)
	p.contexts = append(p.contexts, a)
	if a.Requester != uuid.Nil || a.Effective != uuid.Nil {
		return uuid.Nil, domain.ErrForbidden
	}
	return p.actor, p.err
}

type existingOIDCProbe struct {
	app.HydraAdmin
	row             app.OIDCClientRow
	registered      *app.HydraClient
	clientErr       error
	login           app.HydraLoginRequest
	consent         app.HydraConsentRequest
	session         identity.Session
	sessionErr      error
	loginAccepted   *app.HydraLoginAccept
	consentAccepted *app.HydraConsentAccept
	rejected        *app.HydraReject
	created         bool
	identityReads   int
}

func (*existingOIDCProbe) OIDCClients(context.Context) ([]app.OIDCClientRow, error) {
	return nil, errors.New("unrelated clients must not be expanded")
}

func (p *existingOIDCProbe) OIDCClient(_ context.Context, id string) (*app.OIDCClientRow, error) {
	if id != p.row.Client.ClientID {
		return nil, domain.ErrNotFound
	}
	return &p.row, nil
}

func (p *existingOIDCProbe) Client(context.Context, string) (*app.HydraClient, error) {
	return p.registered, p.clientErr
}

func (p *existingOIDCProbe) CreateClient(context.Context, *app.HydraClient) (*app.HydraClient, error) {
	p.created = true
	return nil, errors.New("login must never provision a client")
}

func (p *existingOIDCProbe) LoginRequest(context.Context, string) (*app.HydraLoginRequest, error) {
	return &p.login, nil
}

func (p *existingOIDCProbe) AcceptLogin(_ context.Context, _ string, in app.HydraLoginAccept) (string, error) {
	p.loginAccepted = &in
	return "accepted", nil
}

func (p *existingOIDCProbe) RejectLogin(_ context.Context, _ string, in app.HydraReject) (string, error) {
	p.rejected = &in
	return "rejected", nil
}

func (p *existingOIDCProbe) Session(context.Context, string) (*identity.Session, error) {
	return &p.session, p.sessionErr
}

func (p *existingOIDCProbe) Identity(_ context.Context, id uuid.UUID) (*identity.Identity, error) {
	p.identityReads++
	return &identity.Identity{ID: id, Email: "bound@example.test", EmailVerified: true}, nil
}

func (p *existingOIDCProbe) ConsentRequest(context.Context, string) (*app.HydraConsentRequest, error) {
	return &p.consent, nil
}

func (p *existingOIDCProbe) AcceptConsent(_ context.Context, _ string, in app.HydraConsentAccept) (string, error) {
	p.consentAccepted = &in
	return "consented", nil
}

func (p *existingOIDCProbe) RejectConsent(_ context.Context, _ string, in app.HydraReject) (string, error) {
	p.rejected = &in
	return "rejected", nil
}

func existingOIDC(t *testing.T) (*app.OIDCProvider, *existingOIDCProbe, *existingIdentityLookup) {
	t.Helper()
	p := &existingOIDCProbe{}
	p.row = app.OIDCClientRow{PolicyRef: "web@1", Claims: []string{app.ClaimActorID, app.ClaimEmail, app.ClaimEmailVerified},
		Client: app.HydraClient{ClientID: "web", Scope: "openid email", GrantTypes: []string{"authorization_code", "refresh_token"},
			ResponseTypes: []string{"code"}, RedirectURIs: []string{"https://web.test/callback"}, Audience: []string{"web"}},
		Consent: app.ConsentRule{Scopes: []string{"openid", "email"}}}
	registered := p.row.Client
	registered.Metadata = map[string]any{"alkemio_client_policy": p.row.PolicyRef}
	p.registered = &registered
	p.session = identity.Session{IdentityID: uuid.New(), Methods: []string{"password", "totp"}}
	p.login.Client.ClientID = "web"
	p.consent = app.HydraConsentRequest{Subject: p.session.IdentityID, Client: registered,
		RequestedScope: []string{"openid", "email"}, RequestedAudience: []string{"web"}}
	lookups := &existingIdentityLookup{actor: uuid.New()}
	s := &app.OIDCProvider{Hydra: p, Clients: p, Sessions: p, Identities: p,
		Identity: app.NewLinkedIdentityService(lookups), Admission: lookups, Logger: zap.NewNop(),
		KratosLoginURL: "https://identity.test/login", LoginURL: "https://web.test/api/oidc/login"}
	return s, p, lookups
}

func TestClaimlessNonDeviceIssuanceKeepsItsOwnAdmission(t *testing.T) {
	s, p, lookups := existingOIDC(t)
	p.row.Claims = nil
	lookups.err = domain.ErrNotFound
	redirect, err := prepareTestLogin(s, t.Context(), "challenge", "session-cookie")
	require.NoError(t, err)
	require.Equal(t, "accepted", redirect)
	for _, grant := range []string{"authorization_code", "refresh_token"} {
		var in app.HydraHookRequest
		in.Request.ClientID = p.row.Client.ClientID
		in.Request.GrantTypes = []string{grant}
		in.Request.GrantedScopes = p.row.Consent.Scopes
		in.Request.GrantedAudience = p.row.Client.Audience
		out, err := s.Hook(t.Context(), &in)
		require.NoError(t, err)
		require.Nil(t, out)
	}
	require.Empty(t, lookups.contexts)
}

func TestExistingAccountOIDCLogin(t *testing.T) {
	for _, skip := range []bool{false, true} {
		t.Run(map[bool]string{false: "fresh", true: "remembered"}[skip], func(t *testing.T) {
			s, p, lookups := existingOIDC(t)
			p.login.Skip, p.login.Subject = skip, &p.session.IdentityID
			redirect, err := prepareTestLogin(s, t.Context(), "challenge", "session-cookie")
			require.NoError(t, err)
			require.Equal(t, "accepted", redirect)
			require.Equal(t, p.session.IdentityID, p.loginAccepted.Subject)
			require.Equal(t, p.session.Methods, p.loginAccepted.AMR)
			require.Len(t, lookups.contexts, 1)
			require.False(t, p.created)
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*app.OIDCProvider, *existingOIDCProbe, *existingIdentityLookup)
		code   string
	}{
		{"no remembered session", func(_ *app.OIDCProvider, p *existingOIDCProbe, _ *existingIdentityLookup) {
			p.login.Skip = true
			p.sessionErr = domain.ErrNotFound
		}, "login_required"},
		{"changed identity", func(_ *app.OIDCProvider, p *existingOIDCProbe, _ *existingIdentityLookup) {
			p.login.Skip = true
			other := uuid.New()
			p.login.Subject = &other
		}, "login_required"},
		{"unbound identity", func(_ *app.OIDCProvider, _ *existingOIDCProbe, l *existingIdentityLookup) { l.err = domain.ErrNotFound }, "access_denied"},
		{"unknown client", func(_ *app.OIDCProvider, p *existingOIDCProbe, _ *existingIdentityLookup) {
			p.login.Client.ClientID = "unknown"
		}, "access_denied"},
		{"missing client", func(_ *app.OIDCProvider, p *existingOIDCProbe, _ *existingIdentityLookup) {
			p.clientErr = domain.ErrNotFound
		}, "access_denied"},
		{"changed provenance", func(_ *app.OIDCProvider, p *existingOIDCProbe, _ *existingIdentityLookup) {
			p.registered.Metadata = nil
		}, "access_denied"},
		{"changed declaration", func(_ *app.OIDCProvider, p *existingOIDCProbe, _ *existingIdentityLookup) {
			p.registered.RedirectURIs = []string{"https://foreign.test"}
		}, "access_denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, l := existingOIDC(t)
			tc.change(s, p, l)
			redirect, err := prepareTestLogin(s, t.Context(), "challenge", "session-cookie")
			require.NoError(t, err)
			require.Equal(t, "rejected", redirect)
			require.Equal(t, tc.code, p.rejected.Error)
			require.Nil(t, p.loginAccepted)
			require.False(t, p.created)
		})
	}
	t.Run("dependency errors remain errors", func(t *testing.T) {
		s, p, l := existingOIDC(t)
		fault := errors.New("identity store unavailable")
		l.err = fault
		_, err := prepareTestLogin(s, t.Context(), "challenge", "cookie")
		require.ErrorIs(t, err, fault)
		require.Nil(t, p.loginAccepted)
	})
	t.Run("fresh login without session still verifies declaration", func(t *testing.T) {
		s, p, _ := existingOIDC(t)
		p.sessionErr = domain.ErrNotFound
		redirect, err := prepareTestLogin(s, t.Context(), "challenge", "")
		require.NoError(t, err)
		require.Contains(t, redirect, "https://identity.test/login?return_to=")
		require.Nil(t, p.loginAccepted)
	})
}

func TestExistingAccountOIDCConsentAndRefresh(t *testing.T) {
	s, p, l := existingOIDC(t)
	redirect, err := prepareTestConsent(s, t.Context(), "consent")
	require.NoError(t, err)
	require.Equal(t, "consented", redirect)
	require.Equal(t, l.actor, p.consentAccepted.Session.AccessToken[app.ClaimActorID])
	require.Equal(t, "bound@example.test", p.consentAccepted.Session.IDToken[app.ClaimEmail])
	require.Equal(t, true, p.consentAccepted.Session.IDToken[app.ClaimEmailVerified])
	require.Len(t, l.contexts, 1)

	l.err = domain.ErrNotFound
	p.consentAccepted = nil
	redirect, err = prepareTestConsent(s, t.Context(), "unbound")
	require.NoError(t, err)
	require.Equal(t, "rejected", redirect)
	require.Nil(t, p.consentAccepted)
	l.err = nil
	in := &app.HydraHookRequest{}
	in.Request.ClientID, in.Request.GrantTypes = "web", []string{"refresh_token"}
	in.Request.GrantedScopes, in.Request.GrantedAudience = []string{"openid", "email"}, []string{"web"}
	in.Session.IDToken.Subject = p.session.IdentityID
	in.Session.Extra = app.HydraClaims{app.ClaimActorID: uuid.New(), app.ClaimEmail: "bound@example.test", "undeclared": "drop"}
	out, err := s.Hook(t.Context(), in)
	require.NoError(t, err)
	require.Equal(t, l.actor, out.AccessToken[app.ClaimActorID])
	require.NotContains(t, out.AccessToken, "undeclared")
	in.Session.Extra[app.ClaimActorID] = l.actor
	out, err = s.Hook(t.Context(), in)
	require.NoError(t, err)
	require.Nil(t, out)
	for _, change := range []func(){
		func() { in.Request.GrantedAudience = []string{"foreign"} },
		func() { in.Request.GrantedAudience = []string{"web"}; in.Request.GrantedScopes = []string{"admin"} },
		func() { in.Request.GrantedScopes = []string{"openid"}; l.err = domain.ErrNotFound },
		func() { l.err = nil; p.registered.Metadata = nil },
	} {
		change()
		_, err = s.Hook(t.Context(), in)
		require.ErrorIs(t, err, app.ErrTokenDenied)
	}
	require.False(t, p.created)
}

func TestExistingAccountOIDCDeviceClientsRefuseMissingDependencies(t *testing.T) {
	for _, missing := range []string{"devices", "identity"} {
		t.Run(missing, func(t *testing.T) {
			s, p, _ := existingOIDC(t)
			p.row.Consent.DevicePrefix = "device:"
			device := &deviceRevocationProbe{}
			if missing == "identity" {
				s.Devices = device
				s.Identity = nil
			}
			redirect, err := prepareTestLogin(s, t.Context(), "login", "cookie")
			require.NoError(t, err)
			require.Equal(t, "rejected", redirect)
			require.Nil(t, p.loginAccepted)
			redirect, err = prepareTestConsent(s, t.Context(), "consent")
			require.NoError(t, err)
			require.Equal(t, "rejected", redirect)
			require.Nil(t, p.consentAccepted)
			for _, grant := range []string{"authorization_code", "refresh_token"} {
				in := &app.HydraHookRequest{}
				in.Request.ClientID, in.Request.GrantTypes = "web", []string{grant}
				_, err = s.Hook(t.Context(), in)
				require.ErrorIs(t, err, app.ErrTokenDenied)
			}
			require.Empty(t, device.calls)
		})
	}
}

type existingDeviceLoginProbe struct {
	deviceRevocationProbe
	subject uuid.UUID
	client  string
	listErr error
}

func (p *existingDeviceLoginProbe) ClaimingDeviceGrants(ctx context.Context, subject uuid.UUID, client string) ([]app.DeviceGrant, error) {
	a := app.ActorFrom(ctx)
	if a.Requester != uuid.Nil || a.Effective != uuid.Nil || subject != p.subject || client != p.client {
		return nil, domain.ErrForbidden
	}
	p.calls = append(p.calls, "claiming")
	return []app.DeviceGrant{p.grant}, p.listErr
}

func TestExistingAccountOIDCDeviceLoginRetainsRequiredRevocation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		listed  bool
		listErr error
		calls   []string
	}{
		{"confirmed", false, nil, []string{"claiming", "delete", "confirm", "commit"}},
		{"unconfirmed", true, nil, []string{"claiming", "delete", "confirm"}},
		{"listing failure", false, errors.New("device storage unavailable"), []string{"claiming"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, l := existingOIDC(t)
			p.row.Consent.DevicePrefix = "device:"
			d := &existingDeviceLoginProbe{subject: p.session.IdentityID, client: "web", listErr: tc.listErr}
			d.grant = app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: "web", ConsentRequestID: uuid.New()},
				RequesterID: l.actor, EffectiveID: l.actor, Subject: p.session.IdentityID, DeviceID: "old-device"}
			d.listed = tc.listed
			p.HydraAdmin, s.Devices = d, d
			redirect, err := prepareTestLogin(s, t.Context(), "login", "cookie")
			if tc.listed || tc.listErr != nil {
				require.Error(t, err)
				require.Nil(t, p.loginAccepted)
			} else {
				require.NoError(t, err)
				require.Equal(t, "accepted", redirect)
				require.NotNil(t, p.loginAccepted)
			}
			require.Equal(t, tc.calls, d.calls)
		})
	}
}

func TestExistingAccountOIDCVerifyAndLogout(t *testing.T) {
	s, p, _ := existingOIDC(t)
	require.NoError(t, s.VerifyBrowserClient(t.Context(), "web"))
	require.ErrorIs(t, s.VerifyBrowserClient(t.Context(), "unknown"), domain.ErrNotFound)
	p.clientErr = domain.ErrNotFound
	require.ErrorIs(t, s.VerifyBrowserClient(t.Context(), "web"), domain.ErrNotFound)
	p.clientErr = nil
	p.registered.Metadata = nil
	require.ErrorIs(t, s.VerifyBrowserClient(t.Context(), "web"), domain.ErrConflict)
	p.registered.Metadata = map[string]any{"alkemio_client_policy": p.row.PolicyRef}
	p.row.Consent.DevicePrefix = "device:"
	require.ErrorIs(t, s.VerifyBrowserClient(t.Context(), "web"), domain.ErrInvalid)
	require.False(t, p.created)
}

func TestExistingAccountOIDCBindingFailsClosed(t *testing.T) {
	s, p, _ := existingOIDC(t)
	s.Identity = nil
	_, err := prepareTestLogin(s, t.Context(), "login", "cookie")
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = prepareTestConsent(s, t.Context(), "consent")
	require.ErrorIs(t, err, domain.ErrInvalid)
	in := &app.HydraHookRequest{}
	in.Request.ClientID, in.Request.GrantTypes = "web", []string{"refresh_token"}
	in.Request.GrantedScopes, in.Request.GrantedAudience = []string{"openid"}, []string{"web"}
	in.Session.IDToken.Subject = p.session.IdentityID
	_, err = s.Hook(t.Context(), in)
	require.ErrorIs(t, err, app.ErrTokenDenied)
	require.Nil(t, p.loginAccepted)
	require.Nil(t, p.consentAccepted)
}

func TestExistingAccountOIDCRegisteredClientEquality(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*app.HydraClient)
	}{
		{"client ID", func(c *app.HydraClient) { c.ClientID = "foreign" }},
		{"policy reference", func(c *app.HydraClient) { c.Metadata["alkemio_client_policy"] = "foreign@1" }},
		{"policy type", func(c *app.HydraClient) { c.Metadata["alkemio_client_policy"] = 1 }},
		{"client name", func(c *app.HydraClient) { c.ClientName = "foreign" }},
		{"scope", func(c *app.HydraClient) { c.Scope = "openid" }},
		{"authentication method", func(c *app.HydraClient) { c.TokenEndpointAuthMethod = "client_secret_basic" }},
		{"client URI", func(c *app.HydraClient) { c.ClientURI = "https://foreign.test" }},
		{"logo URI", func(c *app.HydraClient) { c.LogoURI = "https://foreign.test/logo" }},
		{"terms URI", func(c *app.HydraClient) { c.TosURI = "https://foreign.test/terms" }},
		{"policy URI", func(c *app.HydraClient) { c.PolicyURI = "https://foreign.test/policy" }},
		{"grant types", func(c *app.HydraClient) { c.GrantTypes = []string{"client_credentials"} }},
		{"response types", func(c *app.HydraClient) { c.ResponseTypes = []string{"token"} }},
		{"redirects", func(c *app.HydraClient) { c.RedirectURIs = []string{"https://foreign.test/callback"} }},
		{"logout redirects", func(c *app.HydraClient) { c.PostLogoutRedirectURIs = []string{"https://foreign.test"} }},
		{"audience", func(c *app.HydraClient) { c.Audience = []string{"foreign"} }},
		{"lifespan", func(c *app.HydraClient) { c.AuthCodeAccessTokenLifespan = "1h" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, probe, _ := existingOIDC(t)
			tc.change(probe.registered)
			require.ErrorIs(t, service.VerifyBrowserClient(t.Context(), "web"), domain.ErrConflict)
			require.False(t, probe.created)
		})
	}
	t.Run("provider normalization", func(t *testing.T) {
		service, probe, _ := existingOIDC(t)
		probe.registered.GrantTypes = []string{"refresh_token", "authorization_code"}
		probe.row.Client.AuthCodeAccessTokenLifespan = "1h"
		probe.registered.AuthCodeAccessTokenLifespan = "60m"
		require.NoError(t, service.VerifyBrowserClient(t.Context(), "web"))
		require.False(t, probe.created)
	})
	t.Run("missing provider client", func(t *testing.T) {
		service, probe, _ := existingOIDC(t)
		probe.registered = nil
		require.ErrorIs(t, service.VerifyBrowserClient(t.Context(), "web"), domain.ErrConflict)
		require.False(t, probe.created)
	})
}

// Feed prepared payloads to the fake issuer so these tests can inspect the policy output.
func prepareTestLogin(s *app.OIDCProvider, ctx context.Context, challenge, cookie string) (string, error) {
	prepared, err := s.PrepareLogin(ctx, challenge, cookie)
	if err != nil {
		return "", err
	}
	if prepared.Redirect != "" {
		return prepared.Redirect, nil
	}
	return s.Hydra.AcceptLogin(ctx, challenge, prepared.Accept)
}

func prepareTestConsent(s *app.OIDCProvider, ctx context.Context, challenge string) (string, error) {
	prepared, err := s.PrepareConsent(ctx, challenge)
	if err != nil {
		return "", err
	}
	if prepared.Redirect != "" {
		return prepared.Redirect, nil
	}
	redirect, err := s.Hydra.AcceptConsent(ctx, challenge, prepared.Accept)
	if err != nil {
		return "", err
	}
	if err := s.PromoteAccepted(ctx, prepared.Device); err != nil {
		return "", err
	}
	return redirect, nil
}
