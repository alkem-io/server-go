package matrixclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestBearerMountRequiresCredentialsOnEverySyncRoute(t *testing.T) {
	a, provider := newAuthFixture()
	fixture := &fakeClassic{}
	routes := &SyncRoutes{Sync: fixture, ThreadReads: fixture}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: testBearer(a), Routes: routes.ConversationStrictRoutes(fixture, nil)}, RouteGroup{Authenticate: testBearer(a), Routes: routes.ConversationPeekRoutes(fixture)})
	seen := 0
	require.NoError(t, chi.Walk(router, func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		seen++
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		assert.Equal(t, http.StatusUnauthorized, w.Code, "%s %s", method, path)
		assert.Contains(t, w.Body.String(), "M_MISSING_TOKEN")
		return nil
	}))
	assert.Positive(t, seen)
	assert.Empty(t, provider.tokens)
	assert.Zero(t, provider.grantReads)
}

// Exercise both mounted gateway admissions for a stock bearer request.
func testBearer(a *Auth) func(http.Handler) http.Handler {
	gateway := &Gateway{platform: &SessionAuth{Resolver: &platformResolverWitness{
		result: app.SessionResolution{State: app.SessionAbsent},
	}}, bearer: a}
	return func(next http.Handler) http.Handler {
		return gateway.Admit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := WriteGatewayIdentity(w, r); err != nil {
				WriteError(w, err)
				return
			}
			forwarded := r.Clone(r.Context())
			forwarded.Header.Set(GatewayIdentityHeader, w.Header().Get(GatewayIdentityHeader))
			gateway.Forwarded(next, false).ServeHTTP(w, forwarded)
		}), false)
	}
}

type authProvider struct {
	principal  app.MatrixPrincipal
	grant      app.DeviceGrant
	grantErr   error
	grantReads int
	authErr    error
	tokens     []string
	onGrant    func(context.Context, uuid.UUID, string)
}

func (p *authProvider) Authenticate(_ context.Context, token string) (*app.MatrixPrincipal, error) {
	p.tokens = append(p.tokens, token)
	return &p.principal, p.authErr
}

func (p *authProvider) DeviceGrant(ctx context.Context, effective uuid.UUID, device string) (*app.DeviceGrant, error) {
	p.grantReads++
	if p.onGrant != nil {
		p.onGrant(ctx, effective, device)
	}
	grant := p.grant
	return &grant, p.grantErr
}

func newAuthFixture() (*Auth, *authProvider) {
	actor := uuid.New()
	p := &authProvider{principal: app.MatrixPrincipal{RequesterID: actor, EffectiveID: actor, DeviceID: "DEVICE", ClientID: "element", Subject: uuid.New(), ConsentRequestID: uuid.New()}}
	p.grant = app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: p.principal.ClientID, ConsentRequestID: p.principal.ConsentRequestID}, RequesterID: p.principal.RequesterID, EffectiveID: p.principal.EffectiveID, Subject: p.principal.Subject, DeviceID: p.principal.DeviceID, State: app.DeviceGrantLive}
	a := &Auth{Provider: p, Grants: p, Logger: zap.NewNop(),
		Resolve: func(_ context.Context, actor, subject uuid.UUID) (app.ActorContext, error) {
			return app.ActorContext{Requester: actor, Effective: actor, KratosID: subject}, nil
		},
	}
	return a, p
}

type revokingAuthProvider struct {
	*authProvider
	revoke func(context.Context, app.DeviceGrant, string) (bool, error)
}

func (p revokingAuthProvider) RevokeDeviceGrant(ctx context.Context, grant app.DeviceGrant, token string) (bool, error) {
	return p.revoke(ctx, grant, token)
}

func TestMatrixLogoutRevokesOnlyTheCurrentBearerGrant(t *testing.T) {
	a, provider := newAuthFixture()
	w := httptest.NewRecorder()
	a.Logout(w, bearerRequest("access"))
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.Equal(t, http.StatusServiceUnavailable, authRequest(a, false, bearerRequest("access"), a.Logout).Code)

	concluded := false
	a.Provider = revokingAuthProvider{authProvider: provider, revoke: func(ctx context.Context, g app.DeviceGrant, token string) (bool, error) {
		require.Equal(t, provider.grant, g)
		require.Equal(t, provider.principal.EffectiveID, app.ActorFrom(ctx).Effective)
		require.Equal(t, "access", token)
		return concluded, nil
	}}
	require.Equal(t, http.StatusServiceUnavailable, authRequest(a, false, bearerRequest("access"), a.Logout).Code)
	concluded = true
	ctx, err := a.authenticate(t.Context(), "access")
	require.NoError(t, err)
	stripped := httptest.NewRequest(http.MethodPost, "/v3/logout", nil)
	w = httptest.NewRecorder()
	a.Logout(w, stripped.WithContext(context.WithValue(ctx, bearerRequestKey{}, stripped)))
	require.Equal(t, http.StatusUnauthorized, w.Code)
	response := authRequest(a, false, bearerRequest("access"), a.Logout)
	require.Equal(t, http.StatusOK, response.Code)
	require.JSONEq(t, "{}", response.Body.String())
}

func authRequest(a *Auth, peek bool, req *http.Request, handler http.HandlerFunc) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	if peek {
		req.URL.Path = "/_matrix/client/v3/rooms/!" + uuid.NewString() + ":example.test/messages"
	}
	testBearer(a)(handler).ServeHTTP(w, req)
	return w
}

func bearerRequest(token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func TestBearerCredentialsNeverFallThroughToAnonymous(t *testing.T) {
	for _, peek := range []bool{false, true} {
		for _, tc := range []struct {
			name    string
			headers []string
			query   string
			code    string
		}{
			{"missing", nil, "", "M_MISSING_TOKEN"},
			{"empty header", []string{""}, "", "M_UNKNOWN_TOKEN"},
			{"empty bearer", []string{"Bearer "}, "", "M_UNKNOWN_TOKEN"},
			{"cookie only", nil, "", "M_MISSING_TOKEN"},
			{"wrong scheme", []string{"Basic opaque"}, "", "M_UNKNOWN_TOKEN"},
			{"two headers", []string{"Bearer a", "Bearer b"}, "", "M_UNKNOWN_TOKEN"},
			{"conflicting sources", []string{"Bearer a"}, "access_token=b", "M_UNKNOWN_TOKEN"},
			{"empty query", nil, "access_token=", "M_UNKNOWN_TOKEN"},
			{"duplicate query", nil, "access_token=a&access_token=a", "M_UNKNOWN_TOKEN"},
			{"query whitespace", nil, "access_token=a+b", "M_UNKNOWN_TOKEN"},
			{"broken query encoding", nil, "access_token=%zz", "M_UNKNOWN_TOKEN"},
		} {
			t.Run(fmt.Sprintf("peek=%t/%s", peek, tc.name), func(t *testing.T) {
				a, p := newAuthFixture()
				r := httptest.NewRequest(http.MethodGet, "/?"+tc.query, nil)
				r.AddCookie(&http.Cookie{Name: "alkemio_session", Value: "unrelated-bff-session", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
				for _, h := range tc.headers {
					r.Header.Add("Authorization", h)
				}
				called := false
				w := authRequest(a, peek, r, func(w http.ResponseWriter, _ *http.Request) {
					called = true
					w.WriteHeader(http.StatusNoContent)
				})
				assert.False(t, called)
				assert.Equal(t, http.StatusUnauthorized, w.Code)
				assert.Contains(t, w.Body.String(), tc.code)
				assert.Empty(t, p.tokens)
				assert.Zero(t, p.grantReads)
			})
		}
	}
}

func TestBearerBindsVerifiedActorDeviceAndRefreshIdentity(t *testing.T) {
	a, p := newAuthFixture()
	for _, token := range []string{"original", "refreshed"} {
		w := authRequest(a, false, bearerRequest(token), func(w http.ResponseWriter, r *http.Request) {
			actor := app.ActorFrom(r.Context())
			assert.Equal(t, p.principal.EffectiveID, actor.Effective)
			assert.False(t, actor.Anonymous)
			assert.True(t, actor.Authentication.Authenticated)
			identity, bound := app.MessageIdentityFrom(r.Context())
			require.True(t, bound)
			assert.Equal(t, app.MessageIdentity{Authority: app.MessageAuthorityBearer, DeviceID: "DEVICE", Transport: app.MessageTransportMatrix, GrantRef: &p.grant.DeviceGrantRef}, identity)
			s, ok := SessionFrom(r.Context())
			require.True(t, ok)
			assert.Equal(t, Session{Authority: app.MessageAuthorityBearer, ActorID: p.principal.EffectiveID, DeviceID: "DEVICE"}, s)
			w.WriteHeader(http.StatusNoContent)
		})
		assert.Equal(t, http.StatusNoContent, w.Code)
	}
	assert.Equal(t, []string{"original", "refreshed"}, p.tokens)
	for _, path := range []string{"/?access_token=query", "/?access_token=same"} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if path == "/?access_token=same" {
			r.Header.Set("Authorization", "bEaReR same")
		}
		w := authRequest(a, false, r, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		assert.Equal(t, http.StatusNoContent, w.Code)
	}
}

func TestBearerAuthenticationPreservesRequestContextAndRoute(t *testing.T) {
	type requestKey struct{}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), requestKey{}, "request-value"))
	defer cancel()
	a, _ := newAuthFixture()
	resolve := a.Resolve
	a.Resolve = func(ctx context.Context, actor, subject uuid.UUID) (app.ActorContext, error) {
		assert.Equal(t, "request-value", ctx.Value(requestKey{}))
		return resolve(ctx, actor, subject)
	}
	router := chi.NewRouter()
	router.With(testBearer(a)).Get("/rooms/{roomId}", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "request-value", r.Context().Value(requestKey{}))
		assert.Equal(t, "current-room", PathParam(r, "roomId"))
		assert.NoError(t, r.Context().Err())
		cancel()
		assert.ErrorIs(t, r.Context().Err(), context.Canceled)
		w.WriteHeader(http.StatusNoContent)
	})
	req := bearerRequest("secret").WithContext(ctx)
	req.URL.Path = "/rooms/current-room"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
}

func TestBearerProviderAndActorFailuresDeny(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Auth, *authProvider)
		status int
	}{
		{"expired", func(_ *Auth, p *authProvider) {
			p.authErr = fmt.Errorf("expired: %w", app.ErrUnauthenticated)
		}, 401},
		{"provider outage", func(_ *Auth, p *authProvider) { p.authErr = errors.New("provider unavailable") }, 503},
		{"missing requester", func(_ *Auth, p *authProvider) { p.principal.RequesterID = uuid.Nil }, 503},
		{"missing effective actor", func(_ *Auth, p *authProvider) { p.principal.EffectiveID = uuid.Nil }, 503},
		{"missing device", func(_ *Auth, p *authProvider) { p.principal.DeviceID = "" }, 503},
		{"missing client", func(_ *Auth, p *authProvider) { p.principal.ClientID = "" }, 503},
		{"resolver failure", func(a *Auth, _ *authProvider) {
			a.Resolve = func(context.Context, uuid.UUID, uuid.UUID) (app.ActorContext, error) {
				return app.ActorContext{}, errors.New("database unavailable")
			}
		}, 503},
		{"signed in before a second-factor reset", func(a *Auth, p *authProvider) {
			p.principal.AuthenticatedAt = 1700000000
			a.Resolve = func(ctx context.Context, _, _ uuid.UUID) (app.ActorContext, error) {
				if at := app.ActorFrom(ctx).Authentication.SignedInAt; at == nil || at.Unix() != 1700000000 {
					return app.ActorContext{}, errors.New("sign-in instant not passed")
				}
				return app.ActorContext{}, fmt.Errorf("sign-in cut off: %w", app.ErrUnauthenticated)
			}
		}, 401},
		{"wrong resolved actor", func(a *Auth, _ *authProvider) {
			a.Resolve = func(context.Context, uuid.UUID, uuid.UUID) (app.ActorContext, error) {
				return app.ActorContext{Requester: uuid.New(), Effective: uuid.New()}, nil
			}
		}, 503},
		{"wrong resolved subject", func(a *Auth, _ *authProvider) {
			a.Resolve = func(_ context.Context, actor, _ uuid.UUID) (app.ActorContext, error) {
				return app.ActorContext{Requester: actor, Effective: actor, KratosID: uuid.New()}, nil
			}
		}, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p := newAuthFixture()
			tc.change(a, p)
			w := authRequest(a, true, bearerRequest("secret"), func(http.ResponseWriter, *http.Request) { t.Fatal("must not deliver data") })
			assert.Equal(t, tc.status, w.Code)
			assert.NotContains(t, w.Body.String(), "secret")
			if tc.status == 503 {
				assert.NotEmpty(t, w.Header().Get("Retry-After"))
			}
		})
	}
}

func TestBearerRequiresTheCurrentExactDeviceBinding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Auth, *authProvider)
		status int
	}{
		{"row missing", func(_ *Auth, p *authProvider) { p.grantErr = domain.ErrNotFound }, 401},
		{"read unavailable", func(_ *Auth, p *authProvider) { p.grantErr = errors.New("SQL unavailable") }, 503},
		{"another family", func(_ *Auth, p *authProvider) { p.grant.ConsentRequestID = uuid.New() }, 401},
		{"another client", func(_ *Auth, p *authProvider) { p.grant.ClientID = "other" }, 401},
		{"another subject", func(_ *Auth, p *authProvider) { p.grant.Subject = uuid.New() }, 401},
		{"another requester", func(_ *Auth, p *authProvider) { p.grant.RequesterID = uuid.New() }, 401},
		{"another effective actor", func(_ *Auth, p *authProvider) { p.grant.EffectiveID = uuid.New() }, 401},
		{"another device", func(_ *Auth, p *authProvider) { p.grant.DeviceID = "other" }, 401},
		{"claiming", func(_ *Auth, p *authProvider) { p.grant.State = app.DeviceGrantClaiming }, 401},
		{"revoked", func(_ *Auth, p *authProvider) { p.grant.State = app.DeviceGrantRevoked }, 401},
		{"unknown state", func(_ *Auth, p *authProvider) { p.grant.State = "unknown" }, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p := newAuthFixture()
			tc.change(a, p)
			w := authRequest(a, true, bearerRequest("secret"), func(http.ResponseWriter, *http.Request) { t.Fatal("invalid device delivered data") })
			assert.Equal(t, tc.status, w.Code)
			assert.NotContains(t, w.Body.String(), "secret")
			if tc.status == 401 {
				assert.Contains(t, w.Body.String(), `"soft_logout":false`)
			}
		})
	}
}
