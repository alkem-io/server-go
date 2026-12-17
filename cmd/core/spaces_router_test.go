package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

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
	"github.com/alkem-io/server-go/internal/testkit"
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

func TestSpacesRouterRejectsExcludedEndpointsBeforeTransportOrAuthentication(t *testing.T) {
	t.Parallel()
	router, err := buildRouter(t.Context(), spacesRouterFixture(t))
	require.NoError(t, err)
	for _, path := range []string{"/api/public/graphql", "/api/public/oidc/hook", "/playground", "/share/token", "/rest/internal/identity/resolve",
		"/.well-known/matrix/client", "/_matrix/client/v3/sync", "/api/matrix/_matrix/client/v3/sync", "/wopi/files/test"} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodOptions} {
			t.Run(method+path, func(t *testing.T) {
				request := httptest.NewRequest(method, path, nil)
				request.Header.Set("Origin", "https://platform.test")
				request.Header.Set("Access-Control-Request-Method", http.MethodGet)
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				require.Equal(t, http.StatusNotImplemented, response.Code)
				require.Contains(t, response.Body.String(), "unsupported_endpoint")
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
	require.Equal(t, http.StatusNotImplemented, response.Code)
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

// Readiness pings the database over a connection of its own: with the request pool fully acquired it still
// answers within the probe's one second, and an unreachable database answers 503.
func TestHealthzPingsOutsideTheRequestPool(t *testing.T) {
	d := spacesRouterFixture(t)
	cfg := testkit.EmptyDatabase(t).Config()
	cfg.MinConns, cfg.MaxConns = 0, 2
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	for range 2 {
		conn, err := pool.Acquire(t.Context())
		require.NoError(t, err)
		t.Cleanup(conn.Release)
	}
	busy, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, pool.Ping(busy), context.DeadlineExceeded, "the request pool is fully acquired")
	d.rdb = goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { _ = d.rdb.Close() })
	health := func(pool *pgxpool.Pool) int {
		d.pool = pool
		router, err := buildRouter(t.Context(), d)
		require.NoError(t, err)
		probe, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(probe, http.MethodGet, "/healthz", nil))
		return response.Code
	}
	require.Equal(t, http.StatusOK, health(pool))

	cfg = pool.Config()
	cfg.ConnConfig.Host, cfg.ConnConfig.Port, cfg.ConnConfig.Fallbacks = "127.0.0.1", 1, nil
	unreachable, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(unreachable.Close)
	require.Equal(t, http.StatusServiceUnavailable, health(unreachable))
}

// Concurrent readiness probes hold at most one connection outside the request pool, and it stays open for reuse.
func TestHealthzReusesOneProbeConnection(t *testing.T) {
	d := spacesRouterFixture(t)
	observer := testkit.EmptyDatabase(t)
	cfg := observer.Config()
	cfg.MinConns = 0 // the request pool opens nothing, so every named connection is the probe's
	cfg.ConnConfig.RuntimeParams["application_name"] = "healthz-probe"
	d.pool, _ = pgxpool.NewWithConfig(t.Context(), cfg)
	t.Cleanup(d.pool.Close)
	d.rdb = goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { _ = d.rdb.Close() })
	router, err := buildRouter(t.Context(), d)
	require.NoError(t, err)
	probes := func() (n int) {
		require.NoError(t, observer.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
 WHERE datname=current_database() AND application_name='healthz-probe'`).Scan(&n))
		return n
	}
	var requests sync.WaitGroup
	for range 20 {
		requests.Go(func() {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))
			assert.Equal(t, http.StatusOK, response.Code)
			assert.LessOrEqual(t, probes(), 1, "concurrent probes hold at most one connection")
		})
	}
	requests.Wait()
	require.Equal(t, 1, probes(), "the probe connection stays open for the next probe")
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
