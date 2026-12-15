package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	graphqladapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/session"
	"github.com/alkem-io/server-go/internal/testkit"
)

type sessionReadOutage struct {
	session.Store
	failed session.Store
	down   atomic.Bool
	reads  atomic.Int32
}

func (s *sessionReadOutage) Get(ctx context.Context, sid string) (*session.Session, error) {
	s.reads.Add(1)
	if s.down.Load() {
		return s.failed.Get(ctx, sid)
	}
	return s.Store.Get(ctx, sid)
}

func resolutionStore(t *testing.T) *redisadapter.Store {
	t.Helper()
	require.NotEmpty(t, config.IntegrationRedisAddr())
	client := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	require.NoError(t, client.Ping(t.Context()).Err())
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	return redisadapter.NewStore(client, time.Hour, time.Hour)
}

func resolutionSession() *session.Session {
	now := time.Now()
	return &session.Session{ActorID: uuid.New(), Sub: uuid.New(), CreatedAt: now.Unix(),
		AccessToken: uuid.NewString(), IDToken: uuid.NewString(), ClientID: "session-resolution-test",
		ExpiresAt: now.Add(-time.Hour).Unix(), AbsoluteExpiresAt: now.Add(24 * time.Hour).Unix(),
		AMR: []string{"pwd", "mfa"}, VerifiedEmail: "verified@example.test"}
}

func TestSessionResolutionUsesStoreExpiryAndRechecksRenewal(t *testing.T) {
	store := resolutionStore(t)
	sc := &middleware.SessionConfig{Store: store, CookieName: "session-resolution", Key: mustDecode(key32()), IdleTTL: time.Hour, PrivilegedSessionMaxAge: 5 * time.Minute}
	auth := middleware.AuthConfig{Session: sc, Resolve: func(ctx context.Context, actor, subject uuid.UUID) (app.ActorContext, error) {
		bound := app.ActorFrom(ctx)
		require.Equal(t, actor, bound.Requester)
		require.Equal(t, actor, bound.Effective)
		require.Equal(t, subject, bound.KratosID)
		return bound, nil
	}}
	for _, absolute := range []time.Duration{24 * time.Hour, 10 * time.Minute} {
		record := resolutionSession()
		record.AbsoluteExpiresAt = time.Now().Add(absolute).Unix()
		sid, err := store.Create(t.Context(), record)
		require.NoError(t, err)
		cookie := sc.SessionCookie(middleware.SignSession(sid, sc.Key), 3600)
		stored, err := store.Get(t.Context(), sid)
		require.NoError(t, err)
		request := httptest.NewRequest(http.MethodGet, "/session", nil)
		request.AddCookie(cookie)
		sessions := middleware.NewSessionResolver(auth)
		got := sessions.Resolve(t.Context(), request)
		require.Equal(t, app.SessionValid, got.State)
		require.Equal(t, sid, got.SessionID)
		require.Equal(t, stored.ValidUntil, got.ExpiresAt)
		require.NotEqual(t, time.Unix(record.ExpiresAt, 0), got.ExpiresAt, "an expired OIDC token does not expire the platform session")
		require.Equal(t, time.Unix(record.AbsoluteExpiresAt, 0).UTC(), got.AbsoluteExpiresAt)
		require.Equal(t, record.ActorID, got.Actor.Effective)
		require.True(t, got.Actor.Authentication.Fresh)
		require.Equal(t, record.AMR, got.Actor.Authentication.AuthMethods)
		require.Equal(t, record.VerifiedEmail, got.Actor.VerifiedEmail)
		require.Nil(t, got.Renewal)
		stored.LastExtendedAt = time.Now().Add(-time.Hour).Unix()
		require.NoError(t, store.Update(t.Context(), sid, stored))
		got = sessions.Resolve(t.Context(), request)
		require.Equal(t, app.SessionValid, got.State)
		require.NotNil(t, got.Renewal)
		fresh, err := store.Get(t.Context(), sid)
		require.NoError(t, err)
		require.Equal(t, fresh.ValidUntil, got.ExpiresAt, "renewal reports the store's newly committed expiry")
		require.Equal(t, fresh.ValidUntil, got.Renewal.ExpiresAt)
		require.NoError(t, store.Destroy(t.Context(), sid, "logout"))
		got = sessions.Resolve(t.Context(), request)
		require.Equal(t, app.SessionInvalid, got.State)
		require.Empty(t, got.SessionID)
		require.Zero(t, got.Actor.Effective)
	}
}

func TestGraphQLSessionOutagePreservesCookieAndAbsentBypassesStore(t *testing.T) {
	store := resolutionStore(t)
	closed := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	require.NoError(t, closed.Close())
	fault := &sessionReadOutage{Store: store, failed: redisadapter.NewStore(closed, time.Hour, time.Hour)}
	sc := &middleware.SessionConfig{Store: fault, CookieName: "session-outage", CookieSecure: true, Key: mustDecode(key32()), IdleTTL: time.Hour}
	pool := testkit.RegistryDatabase(t)
	pg := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	handle := "session-outage-" + uuid.NewString()
	actor, err := testkit.SeedUserGraph(t.Context(), pool, &user.User{Email: handle + "@example.test", FirstName: "Session", LastName: "Outage"}, "Session outage")
	require.NoError(t, err)
	boot := &app.BootService{Repository: pg}
	schema := generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(), Resolvers: &resolver.Resolver{Svc: &app.Services{Boot: boot, Subtree: &app.SubtreeService{Repository: pg}}, Cfg: &config.Config{}}})
	var observed atomic.Value
	graph := graphqladapter.NewServer(schema, false, false)
	logger := zaptest.NewLogger(t)
	server := httptest.NewTLSServer(middleware.Auth(middleware.AuthConfig{Session: sc, Resolve: sessionFixtureActor}, zap.NewNop(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed.Store(app.ActorFrom(r.Context()))
		graph.ServeHTTP(w, r.WithContext(app.WithRequestLogger(r.Context(), logger)))
	})))
	t.Cleanup(server.Close)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := server.Client()
	client.Jar = jar
	address, err := url.Parse(server.URL)
	require.NoError(t, err)
	request := func() (int, http.Header, map[string]any) {
		t.Helper()
		response, err := client.Post(server.URL+"/graphql", "application/json", strings.NewReader(`{"query":"{spaces(filter:{kind:SPACE,depths:[0],status:[ACTIVE]},first:1){edges{node{id}} pageInfo{hasNextPage}}}"}`))
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		var body map[string]any
		require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
		return response.StatusCode, response.Header, body
	}
	record := resolutionSession()
	record.ActorID = actor
	sid, err := store.Create(t.Context(), record)
	require.NoError(t, err)
	cookie := sc.SessionCookie(middleware.SignSession(sid, sc.Key), 3600)
	jar.SetCookies(address, []*http.Cookie{cookie})
	fault.down.Store(true)
	status, headers, body := request()
	require.Equal(t, http.StatusServiceUnavailable, status)
	require.Equal(t, "5", headers.Get("Retry-After"))
	require.Empty(t, headers.Values("Set-Cookie"))
	require.Equal(t, "SESSION_STORE_UNAVAILABLE", body["errors"].([]any)[0].(map[string]any)["extensions"].(map[string]any)["code"])
	require.Nil(t, body["data"])
	require.Equal(t, cookie.Value, jar.Cookies(address)[0].Value, "a store outage must not log the browser out")
	jar.SetCookies(address, []*http.Cookie{sc.SessionCookie("", -1)})
	before := fault.reads.Load()
	status, _, body = request()
	require.Equal(t, before, fault.reads.Load(), "an absent cookie bypasses the session store")
	require.Equal(t, http.StatusOK, status)
	require.NotContains(t, body, "errors", body)
	require.False(t, observed.Load().(app.ActorContext).Authentication.Authenticated)
	jar.SetCookies(address, []*http.Cookie{cookie})
	fault.down.Store(false)
	status, _, body = request()
	require.Equal(t, http.StatusOK, status)
	require.NotContains(t, body, "errors", body)
	require.Equal(t, actor, observed.Load().(app.ActorContext).Effective)
	require.True(t, observed.Load().(app.ActorContext).Authentication.Authenticated)
	t.Run("renewal cookie remains identical through the shared port", func(t *testing.T) {
		aged := resolutionSession()
		aged.ActorID = actor
		aged.LastExtendedAt = time.Now().Add(-time.Hour).Unix()
		graphQLSID, err := store.Create(t.Context(), aged)
		require.NoError(t, err)
		graphQLCookie := sc.SessionCookie(middleware.SignSession(graphQLSID, sc.Key), 3600)
		jar.SetCookies(address, []*http.Cookie{graphQLCookie})
		status, headers, body := request()
		require.Equal(t, http.StatusOK, status)
		require.NotContains(t, body, "errors", body)
		require.Equal(t, []string{graphQLCookie.String()}, headers.Values("Set-Cookie"), "GraphQL retains the original renewal cookie bytes and attributes")

		consumerSID, err := store.Create(t.Context(), aged)
		require.NoError(t, err)
		consumerCookie := sc.SessionCookie(middleware.SignSession(consumerSID, sc.Key), 3600)
		sessions := middleware.NewSessionResolver(middleware.AuthConfig{Session: sc, Resolve: sessionFixtureActor})
		r := httptest.NewRequest(http.MethodGet, "/session-consumer", nil)
		r.AddCookie(consumerCookie)
		resolved := sessions.Resolve(t.Context(), r)
		require.Equal(t, app.SessionValid, resolved.State)
		require.NotNil(t, resolved.Renewal)
		w := httptest.NewRecorder()
		sessions.ApplyRenewal(w, *resolved.Renewal)
		require.Equal(t, []string{consumerCookie.String()}, w.Header().Values("Set-Cookie"), "an injected consumer uses the same cookie attributes")
	})
	t.Run("idle-expired signed session follows anonymous admission", func(t *testing.T) {
		absent := &http.Cookie{Name: sc.CookieName, Value: middleware.SignSession("no-such-session", sc.Key), Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 3600}
		jar.SetCookies(address, []*http.Cookie{absent})
		status, headers, body := request()
		require.Equal(t, http.StatusOK, status)
		require.NotContains(t, body, "errors", body)
		require.True(t, observed.Load().(app.ActorContext).Anonymous)
		require.Empty(t, headers.Values("Set-Cookie"))
	})
	for _, invalid := range []string{"tampered", "terminated", "expired"} {
		t.Run(invalid, func(t *testing.T) {
			bad := &http.Cookie{Name: sc.CookieName, Value: cookie.Value, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 3600}
			switch invalid {
			case "tampered":
				bad.Value += "tampered"
			case "terminated":
				require.NoError(t, store.Destroy(t.Context(), sid, "logout"))
			case "expired":
				expired := resolutionSession()
				expired.AbsoluteExpiresAt = time.Now().Add(-time.Hour).Unix()
				expiredID, err := store.Create(t.Context(), expired)
				require.NoError(t, err)
				bad.Value = middleware.SignSession(expiredID, sc.Key)
			}
			jar.SetCookies(address, []*http.Cookie{bad})
			status, _, body := request()
			require.Equal(t, http.StatusUnauthorized, status)
			require.Contains(t, body, "errors", body)
			require.NotContains(t, body, "data")
			require.Empty(t, jar.Cookies(address))
		})
	}
}

type renewalRaceStore struct {
	session.Store
	failed  session.Store
	mode    string
	updated atomic.Bool
	delayed atomic.Bool
}

func (s *renewalRaceStore) Get(ctx context.Context, sid string) (*session.Session, error) {
	if s.mode == "read outage" && s.updated.Load() {
		return s.failed.Get(ctx, sid)
	}
	record, err := s.Store.Get(ctx, sid)
	if err == nil && s.mode == "expires during reread" && s.updated.Load() {
		s.delayed.Store(true)
		timer := time.NewTimer(time.Until(record.ValidUntil) + time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return record, err
}

func (s *renewalRaceStore) Renew(ctx context.Context, sid string, activityAt int64) error {
	if s.mode == "update outage" {
		return s.failed.Renew(ctx, sid, activityAt)
	}
	if s.mode == "logout before" {
		if err := s.Destroy(ctx, sid, "logout"); err != nil {
			return err
		}
	}
	if s.mode == "refresh before" {
		latest, err := s.Store.Get(ctx, sid)
		if err != nil {
			return err
		}
		latest.RefreshToken = "rotated-token"
		latest.LastRefreshedAt = time.Now().Unix()
		if err := s.Update(ctx, sid, latest); err != nil {
			return err
		}
	}
	if err := s.Store.Renew(ctx, sid, activityAt); err != nil {
		return err
	}
	s.updated.Store(true)
	if s.mode == "logout after" {
		return s.Destroy(ctx, sid, "logout")
	}
	return nil
}

func TestSessionActivityPreservesRotatedTokens(t *testing.T) {
	store := resolutionStore(t)
	record := resolutionSession()
	record.CreatedAt = time.Now().Add(-time.Hour).Unix()
	record.RefreshToken = "initial-token"
	sid, err := store.Create(t.Context(), record)
	require.NoError(t, err)
	fault := &renewalRaceStore{Store: store, mode: "refresh before"}
	sc := &middleware.SessionConfig{Store: fault, CookieName: "renewal-race", Key: mustDecode(key32()), IdleTTL: time.Hour}
	request := httptest.NewRequest(http.MethodGet, "/session", nil)
	request.AddCookie(sc.SessionCookie(middleware.SignSession(sid, sc.Key), 3600))
	resolved := middleware.NewSessionResolver(middleware.AuthConfig{Session: sc, Resolve: sessionFixtureActor}).Resolve(t.Context(), request)
	require.Equal(t, app.SessionValid, resolved.State)
	require.NotNil(t, resolved.Renewal)
	updated, err := store.Get(t.Context(), sid)
	require.NoError(t, err)
	require.Equal(t, "rotated-token", updated.RefreshToken)
	require.NotZero(t, updated.LastRefreshedAt)
}

func TestSessionRenewalNeverAuthenticatesAfterLogoutOrAnOutage(t *testing.T) {
	store := resolutionStore(t)
	closed := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	require.NoError(t, closed.Close())
	for _, mode := range []string{"logout before", "logout after", "update outage", "read outage", "expires during reread"} {
		t.Run(mode, func(t *testing.T) {
			record := resolutionSession()
			record.CreatedAt = time.Now().Add(-time.Hour).Unix()
			if mode == "expires during reread" {
				record.AbsoluteExpiresAt = time.Now().Add(2 * time.Second).Unix()
			}
			sid, err := store.Create(t.Context(), record)
			require.NoError(t, err)
			fault := &renewalRaceStore{Store: store, failed: redisadapter.NewStore(closed, time.Hour, time.Hour), mode: mode}
			sc := &middleware.SessionConfig{Store: fault, CookieName: "renewal-race", Key: mustDecode(key32()), IdleTTL: time.Hour}
			auth := middleware.AuthConfig{Session: sc, Resolve: sessionFixtureActor}
			cookie := sc.SessionCookie(middleware.SignSession(sid, sc.Key), 3600)
			resolveRequest := httptest.NewRequest(http.MethodGet, "/session", nil)
			resolveRequest.AddCookie(cookie)
			resolved := middleware.NewSessionResolver(auth).Resolve(t.Context(), resolveRequest)
			want := app.SessionInvalid
			if strings.Contains(mode, "outage") {
				want = app.SessionUnavailable
			}
			require.Equal(t, want, resolved.State)
			if mode == "expires during reread" {
				require.True(t, fault.delayed.Load(), "the store read must be live before its delayed response expires")
			}
			require.Zero(t, resolved.Actor.Effective)
			require.Empty(t, resolved.SessionID)
			require.Nil(t, resolved.Renewal, "a failed renewal must never extend the browser cookie")
			var called bool
			handler := middleware.Auth(auth, zap.NewNop(), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				called = true
				require.True(t, app.ActorFrom(r.Context()).Anonymous)
			}))
			request := httptest.NewRequest(http.MethodPost, "/graphql", nil)
			request.AddCookie(cookie)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			switch {
			case want == app.SessionUnavailable:
				require.Equal(t, http.StatusServiceUnavailable, response.Code)
				require.False(t, called)
				require.Empty(t, response.Result().Cookies())
			case mode == "expires during reread":
				// This second request arrives after the key expired. The prior
				// request saw the cutoff and was refused without extending it.
				require.True(t, called)
				require.Equal(t, http.StatusOK, response.Code)
				require.Empty(t, response.Result().Cookies())
			default:
				require.False(t, called)
				require.Equal(t, http.StatusUnauthorized, response.Code)
				require.Equal(t, -1, response.Result().Cookies()[0].MaxAge)
			}
		})
	}
}
