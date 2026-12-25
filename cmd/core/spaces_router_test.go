package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/session"
)

func spacesRouterFixture(t *testing.T) routerDeps {
	t.Helper()
	var issuer string
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		require.NoError(t, json.NewEncoder(w).Encode(map[string]string{
			"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token",
			"jwks_uri": issuer + "/keys", "end_session_endpoint": issuer + "/logout", "revocation_endpoint": issuer + "/revoke",
		}))
	}))
	issuer = metadata.URL
	t.Cleanup(metadata.Close)
	pool, err := pgxpool.New(t.Context(), "postgres://localhost/unused?connect_timeout=1")
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	client := goredis.NewClient(&goredis.Options{Addr: "localhost:1", MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	cfg := &config.Config{}
	cfg.Identity.Enabled, cfg.Identity.PublicBaseURL = true, "https://platform.test"
	cfg.Identity.CORSAllowedOrigins = []string{"https://platform.test"}
	cfg.Identity.Session.PreAuthSigningKey = strings.Repeat("ab", 32)
	cfg.Identity.Session.AbsoluteTTLS = 3600
	cfg.Identity.OIDC = config.OIDC{IssuerURL: issuer, ClientID: "web", RedirectURI: "https://platform.test/api/auth/oidc/callback", HTTPTimeout: time.Second}
	return routerDeps{cfg: cfg, pool: pool, rdb: client, logger: zap.NewNop(),
		private:    http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
		identity:   &identityRuntime{provider: &app.OIDCProvider{}},
		sessionCfg: &middleware.SessionConfig{Store: redisadapter.NewStore(client, time.Hour, time.Hour), CookieName: "session", Key: make([]byte, 32), IdleTTL: time.Hour},
	}
}

// Every path Core does not serve answers 404 before transport or authentication, the removed MCP key routes among them
// (FR-016, #305).
func TestSpacesRouterRejectsExcludedEndpointsBeforeTransportOrAuthentication(t *testing.T) {
	t.Parallel()
	router, err := buildRouter(t.Context(), spacesRouterFixture(t))
	require.NoError(t, err)
	for _, path := range []string{"/api/public/graphql", "/api/public/oidc/hook", "/playground", "/share/token", "/rest/internal/identity/resolve",
		"/.well-known/matrix/client", "/_matrix/client/v3/sync", "/api/matrix/_matrix/client/v3/sync", "/wopi/files/test",
		"/api/private/rest/mcp/api-keys", "/api/private/rest/mcp/api-keys/" + uuid.NewString(), "/api/private/rest/mcp/nothing-here"} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodOptions} {
			t.Run(method+path, func(t *testing.T) {
				request := httptest.NewRequest(method, path, nil)
				request.Header.Set("Origin", "https://platform.test")
				request.Header.Set("Access-Control-Request-Method", http.MethodGet)
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				require.Equal(t, http.StatusNotFound, response.Code)
				require.Contains(t, response.Body.String(), "not_found")
				require.Empty(t, response.Header().Values("Set-Cookie"))
			})
		}
	}
	for _, path := range []string{"/internal/authz/file", gatewayAppAuth, gatewayActorAuth, gatewayGraphQL} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(method, path, nil))
			require.Equal(t, http.StatusNotFound, response.Code, "internal routes exist only on the internal listener")
			require.Empty(t, response.Header().Values("Set-Cookie"))
		}
	}
	request := httptest.NewRequest(http.MethodPost, "/graphql", nil)
	request.Header.Set("X-Forwarded-Prefix", "/api/public")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusNotFound, response.Code, "the stripped public mount is not served")
}

func TestNonInteractiveLoginRouteGate(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                string
		production, enabled bool
		status              int
	}{
		{name: "disabled", status: http.StatusNotFound},
		{name: "production", production: true, enabled: true, status: http.StatusNotFound},
		{name: "enabled in development", enabled: true, status: http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := spacesRouterFixture(t)
			d.cfg.Server.Production = tt.production
			d.cfg.NonInteractive = config.NonInteractive{Enabled: tt.enabled, SigningKey: strings.Repeat("ab", 32), TokenTTLS: 14400}
			d.identity.provider.Identity = app.NewLinkedIdentityService(nil)
			router, err := buildRouter(t.Context(), d)
			require.NoError(t, err)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/auth/non-interactive-login", strings.NewReader("{}")))
			require.Equal(t, tt.status, response.Code)
		})
	}
}

func TestSpacesRouterMountsBFFAndPrivateHookWithoutMatrix(t *testing.T) {
	t.Parallel()
	d := spacesRouterFixture(t)
	router, err := buildRouter(t.Context(), d)
	require.NoError(t, err)
	for _, path := range []string{"/api/private/graphql", "/graphql"} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, nil))
		require.Equal(t, http.StatusNoContent, response.Code)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/auth/oidc/login?returnTo=%2Fspaces", nil))
	require.Equal(t, http.StatusFound, response.Code)
	redirect, err := url.Parse(response.Header().Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "/authorize", redirect.Path)
	require.Equal(t, "S256", redirect.Query().Get("code_challenge_method"))
	require.NotEmpty(t, redirect.Query().Get("state"))
	require.NotEmpty(t, redirect.Query().Get("nonce"))
	require.NotEmpty(t, response.Result().Cookies())
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/oidc/hook", strings.NewReader(`{`)))
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.Contains(t, response.Body.String(), "invalid_request")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/auth/oidc/logout", nil))
	require.Equal(t, http.StatusNoContent, response.Code)
	require.NoError(t, d.rdb.Close())
	d.pool.Close()
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
}

func TestIssuerRevocationForwardsToHydraWithoutMatrix(t *testing.T) {
	t.Parallel()
	form := url.Values{"client_id": {"web"}, "token": {"test-refresh-token"}}
	hydra := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/oauth2/revoke", r.URL.Path)
		assert.NoError(t, r.ParseForm())
		assert.Equal(t, form, r.PostForm)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(hydra.Close)
	d := spacesRouterFixture(t)
	d.cfg.Identity.HydraPublicInternalURL = hydra.URL
	router, err := buildRouter(t.Context(), d)
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/api/oidc/revoke", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusNoContent, response.Code)
}

func TestProductionGraphiQLAndPrivateIntrospection(t *testing.T) {
	t.Parallel()
	d := spacesRouterFixture(t)
	d.cfg.Server.Production = true
	now := time.Now()
	d.sessionCfg.Store = &gatewaySessionStore{record: &session.Session{
		ActorID: uuid.New(), Sub: uuid.New(), CreatedAt: now.Unix(),
		AbsoluteExpiresAt: now.Add(time.Hour).Unix(), ValidUntil: now.Add(time.Hour),
	}}
	d.auth = middleware.AuthConfig{Session: d.sessionCfg, Resolve: func(ctx context.Context, _, _ uuid.UUID) (app.ActorContext, error) {
		return app.ActorFrom(ctx), nil
	}}
	schema := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{}, Directives: resolver.Directives()})
	d.private = middleware.Auth(d.auth, d.logger, graphadapter.NewServer(schema, d.cfg.Server.DevMode, false))
	router, err := buildRouter(t.Context(), d)
	require.NoError(t, err)

	page := httptest.NewRequest(http.MethodGet, "/api/private/graphiql", nil)
	anonymous := httptest.NewRecorder()
	router.ServeHTTP(anonymous, page)
	require.Equal(t, http.StatusUnauthorized, anonymous.Code)

	cookie := gatewayTestCookie(d.sessionCfg)
	page.AddCookie(cookie)
	signedIn := httptest.NewRecorder()
	router.ServeHTTP(signedIn, page)
	require.Equal(t, http.StatusOK, signedIn.Code)
	require.Contains(t, signedIn.Header().Get("Content-Type"), "text/html")
	require.Empty(t, signedIn.Header().Get("Content-Security-Policy"))
	require.Contains(t, signedIn.Body.String(), "https://cdn.jsdelivr.net/npm/graphiql@")
	require.Contains(t, signedIn.Body.String(), `integrity="sha256-`)
	require.Contains(t, signedIn.Body.String(), `"/api/private/graphql"`)

	const query = `{"query":"{ __schema { queryType { name } } }"}`
	request := httptest.NewRequest(http.MethodPost, "/api/private/graphql", strings.NewReader(query))
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(cookie)
	private := httptest.NewRecorder()
	router.ServeHTTP(private, request)
	require.Equal(t, http.StatusOK, private.Code)
	var result struct {
		Data       json.RawMessage
		Errors     []json.RawMessage
		Extensions map[string]json.RawMessage
	}
	require.NoError(t, json.Unmarshal(private.Body.Bytes(), &result))
	require.Empty(t, result.Errors)
	require.JSONEq(t, `{"__schema":{"queryType":{"name":"Query"}}}`, string(result.Data))
	require.NotContains(t, result.Extensions, "sqlQueries")
	require.NotContains(t, result.Extensions, "dbTimeMs")

	request = httptest.NewRequest(http.MethodPost, "/api/public/graphql", strings.NewReader(query))
	request.Header.Set("Content-Type", "application/json")
	public := httptest.NewRecorder()
	graphadapter.NewServer(schema, d.cfg.Server.DevMode, true).ServeHTTP(public, request)
	require.Contains(t, public.Body.String(), `"FORBIDDEN_OPERATION"`)
}

func TestSpacesRouterRejectsWholeGraphQLOperationBeforeResolvers(t *testing.T) {
	t.Parallel()
	d := spacesRouterFixture(t)
	executable := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{}, Directives: resolver.Directives()})
	d.private = middleware.RequestID(d.logger, middleware.Auth(middleware.AuthConfig{}, d.logger,
		graphadapter.NewServer(executable, false, false)))
	router, err := buildRouter(t.Context(), d)
	require.NoError(t, err)
	for _, path := range []string{"/api/private/graphql", "/graphql"} {
		for _, test := range []struct{ query, code string }{
			{`{spaces(filter:{kind:SPACE,depths:[1],status:[ACTIVE]}){edges{node{id}}}}`, "UNAVAILABLE"}, // an unserved filter shape
			{`mutation{first:ops(command:"prune-notifications"){ok} invalid:ops(command:1){ok}}`, "VALIDATION"},
			{`mutation{ops(command:"outbox-replay",args:{ids:["1"],capability:"test"},unexpected:true){ok}}`, "VALIDATION"},
			{`{spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]}){edges{node{id}}} later:spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},after:"invalid"){edges{node{id}}}}`, "VALIDATION"},
		} {
			body, err := json.Marshal(map[string]string{"query": test.query})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			var result struct {
				Data   any `json:"data"`
				Errors []struct {
					Extensions map[string]string `json:"extensions"`
				} `json:"errors"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			require.Len(t, result.Errors, 1, response.Body.String())
			require.Equal(t, test.code, result.Errors[0].Extensions["code"], response.Body.String())
			require.Nil(t, result.Data)
		}
	}
}
