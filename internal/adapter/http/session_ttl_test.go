package http

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/session"
)

// newTTLHarness wires the BFF + the chain-protected /ping route against REAL
// Redis (idle expiry is physical key expiry) with test-shortened TTLs.
func newTTLHarness(t *testing.T, idle, absolute, guestIdle time.Duration) *bffHarness {
	t.Helper()
	addr := config.IntegrationRedisAddr()
	require.NotEmpty(t, addr, "REDIS_ADDR required")
	rdb := goredis.NewClient(&goredis.Options{Addr: addr})
	require.NoError(t, rdb.Ping(context.Background()).Err(), "redis not reachable")
	t.Cleanup(func() { _ = rdb.Close() })

	const clientID = "alkemio-web-go"
	op := newStubOP(t)
	sc := &middleware.SessionConfig{
		Store:        redisadapter.NewStore(rdb, idle, guestIdle),
		CookieName:   "alkemio_session_ttltest",
		Key:          mustDecode(key32()),
		IdleTTL:      idle,
		GuestIdleTTL: guestIdle,
	}
	r := chi.NewRouter()
	deps := Deps{
		SecondFactorWays:   zeroSecondFactorWays,
		SecondFactorStatus: noSecondFactorRequirement,
		Session:            sc,
		OIDC:               config.OIDC{IssuerURL: op.srv.URL, ClientID: clientID, RedirectURI: "http://localhost:3000/api/auth/oidc/callback", RefreshLeewayS: 30, HTTPTimeout: time.Second},
		PreAuthKey:         key32(),
		AbsoluteTTL:        absolute,
		Logger:             zap.NewNop(),
	}
	if err := Routes(context.Background(), r, deps); err != nil {
		t.Fatalf("routes: %v", err)
	}
	// The sliding activity path: the auth chain (probe never extends).
	r.Handle("/ping", middleware.Auth(middleware.AuthConfig{Session: sc, Resolve: sessionFixtureActor}, zap.NewNop(),
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })))
	srv := newServerForRouter(t, r)
	return &bffHarness{t: t, op: op, srv: srv, client: newBFFClient(), sc: sc}
}

// Idle expiry without activity; sliding keeps the session past the
// idle window; the absolute ceiling kills it regardless — all observable via
// the probe endpoint.
func TestSessionTTLDiscipline(t *testing.T) {
	if testing.Short() {
		t.Skip("wall-clock TTL test")
	}

	t.Run("idle expiry", func(t *testing.T) {
		t.Parallel()
		h := newTTLHarness(t, 3*time.Second, 60*time.Second, 3*time.Second)
		h.login("/")
		if res := h.get("/api/auth/oidc/id-token-hint"); res.status != http.StatusOK {
			t.Fatalf("fresh probe: %d", res.status)
		}
		time.Sleep(4 * time.Second) // no activity past the idle window
		if res := h.get("/api/auth/oidc/id-token-hint"); res.status != http.StatusUnauthorized {
			t.Fatalf("probe after idle expiry: want 401, got %d", res.status)
		}
	})

	t.Run("sliding then absolute ceiling", func(t *testing.T) {
		t.Parallel()
		const idle, absolute = 4 * time.Second, 8 * time.Second
		h := newTTLHarness(t, idle, absolute, idle)
		h.login("/")
		start := time.Now()
		slid := false
		for time.Since(start) < absolute+2*time.Second {
			time.Sleep(time.Second)
			res := h.get("/ping") // chain activity slides the window
			if time.Since(start) > idle+time.Second && time.Since(start) < absolute-time.Second &&
				res.status == http.StatusOK {
				// Alive past the idle window only because activity slid it.
				if probe := h.get("/api/auth/oidc/id-token-hint"); probe.status == http.StatusOK {
					slid = true
				}
			}
		}
		if !slid {
			t.Fatal("session did not slide past the idle window despite activity")
		}
		if res := h.get("/api/auth/oidc/id-token-hint"); res.status != http.StatusUnauthorized {
			t.Fatalf("probe past absolute ceiling: want 401, got %d", res.status)
		}
	})
}

func TestGuestSessionActivityRenewsUsingGuestIdleWindow(t *testing.T) {
	const guestIdle = 20 * time.Second
	h := newTTLHarness(t, time.Hour, 2*time.Hour, guestIdle)
	now := time.Now().Unix()
	record := &session.Session{ActorID: uuid.New(), CreatedAt: now - 15, AbsoluteExpiresAt: now + 60}
	sid, err := h.sc.Store.Create(t.Context(), record)
	require.NoError(t, err)
	base, err := url.Parse(h.srv.URL)
	require.NoError(t, err)
	h.client.Jar.SetCookies(base, []*http.Cookie{h.sc.SessionCookie(middleware.SignSession(sid, h.sc.Key), 0)})
	response := h.get("/ping")
	require.Equal(t, http.StatusOK, response.status)
	issued := (&http.Response{Header: response.header}).Cookies()
	require.Len(t, issued, 1)
	require.InDelta(t, guestIdle.Seconds(), issued[0].MaxAge, 2)
	updated, err := h.sc.Store.Get(t.Context(), sid)
	require.NoError(t, err)
	require.GreaterOrEqual(t, updated.LastExtendedAt, now)
	require.Equal(t, record.AbsoluteExpiresAt, updated.AbsoluteExpiresAt)
}
