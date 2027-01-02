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
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/session"
)

func TestOfferGuestUpgradeCallbackPreservesSessionDuringReadOutage(t *testing.T) {
	ctx := t.Context()
	addr := config.IntegrationRedisAddr()
	require.NotEmpty(t, addr, "REDIS_ADDR required")
	liveClient := goredis.NewClient(&goredis.Options{Addr: addr})
	t.Cleanup(func() { require.NoError(t, liveClient.Close()) })
	require.NoError(t, liveClient.Ping(ctx).Err())
	closedClient := goredis.NewClient(&goredis.Options{Addr: addr})
	require.NoError(t, closedClient.Close())
	live := redisadapter.NewStore(liveClient, time.Minute, time.Minute)
	sessions := &sessionReadOutage{Store: live, failed: redisadapter.NewStore(closedClient, time.Minute, time.Minute)}
	sc := &middleware.SessionConfig{Store: sessions, CookieName: "off1-upgrade-session", Key: mustDecode(key32()), IdleTTL: time.Minute}
	op := newStubOP(t)
	core, logs := observer.New(zap.ErrorLevel)
	router := chi.NewRouter()
	require.NoError(t, Routes(ctx, router, Deps{
		SecondFactorWays:   zeroSecondFactorWays,
		SecondFactorStatus: noSecondFactorRequirement, WakeActorSyncs: noSyncWake,
		Session: sc, Offers: &app.OfferService{Sessions: sessions}, PreAuthKey: key32(), AbsoluteTTL: time.Hour,
		OIDC:   config.OIDC{IssuerURL: op.srv.URL, ClientID: op.clientID, RedirectURI: "http://localhost:3000/api/auth/oidc/callback", HTTPTimeout: 5 * time.Second},
		Logger: zap.New(core),
	}))
	h := &bffHarness{t: t, op: op, srv: newServerForRouter(t, router), client: newBFFClient(), sc: sc}
	base, err := url.Parse(h.srv.URL)
	require.NoError(t, err)
	base.Path = "/"
	cleanSID := func(sid string) {
		t.Cleanup(func() { require.NoError(t, liveClient.Del(context.WithoutCancel(ctx), "alkemio:sid:"+sid).Err()) })
	}
	now := time.Now().Unix()
	guest := &session.Session{ActorID: uuid.New(), CreatedAt: now, AbsoluteExpiresAt: now + 3600}
	guestSID, err := live.Create(ctx, guest)
	require.NoError(t, err)
	cleanSID(guestSID)
	cookie := sc.SessionCookie(middleware.SignSession(guestSID, sc.Key), 60)
	h.client.Jar.SetCookies(base, []*http.Cookie{cookie})
	sessions.down.Store(true)
	failed := h.login("/spaces")
	require.Equal(t, http.StatusServiceUnavailable, failed.status)
	require.Equal(t, middleware.SessionRetryAfter, failed.header.Get("Retry-After"))
	errorID := failed.header.Get("X-Error-ID")
	require.NoError(t, uuid.Validate(errorID))
	require.JSONEq(t, `{"error":"temporarily_unavailable","errorId":"`+errorID+`"}`, failed.body)
	require.NotEmpty(t, op.lastMintedRefreshToken(), "the signed OIDC exchange completed")
	require.Len(t, logs.FilterMessage("guest upgrade failed").All(), 1)
	require.EqualValues(t, 1, sessions.reads.Load())
	for _, returned := range (&http.Response{Header: failed.header}).Cookies() {
		require.NotEqual(t, sc.CookieName, returned.Name, "the callback only clears the pre-auth cookie")
	}
	require.Equal(t, []*http.Cookie{cookie}, h.client.Jar.Cookies(base))
	stored, err := live.Get(ctx, guestSID)
	require.NoError(t, err)
	require.Equal(t, guest.ActorID, stored.ActorID)
	require.True(t, stored.LiveAt(time.Now()))

	sessions.down.Store(false)
	require.NoError(t, live.Destroy(ctx, guestSID, "logout"))
	registeredSID, err := live.Create(ctx, resolutionSession())
	require.NoError(t, err)
	cleanSID(registeredSID)
	for _, test := range []struct{ name, value string }{
		{"terminated guest", cookie.Value},
		{"already signed in", middleware.SignSession(registeredSID, sc.Key)},
		{"malformed cookie", "invalid-cookie"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h.client.Jar.SetCookies(base, []*http.Cookie{sc.SessionCookie(test.value, 60)})
			response := h.login("/spaces")
			require.Equal(t, http.StatusFound, response.status, response.body)
			require.Equal(t, "/spaces", response.header.Get("Location"))
			cookies := h.client.Jar.Cookies(base)
			require.Len(t, cookies, 1)
			handle, ok := middleware.VerifySessionCookie(cookies[0].Value, sc.Key)
			require.True(t, ok)
			cleanSID(handle)
			authenticated, err := live.Get(ctx, handle)
			require.NoError(t, err)
			require.Equal(t, op.sub, authenticated.Sub)
			require.Equal(t, op.actorID, authenticated.ActorID)
		})
	}
}
