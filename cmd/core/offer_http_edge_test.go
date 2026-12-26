package main

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/session"
)

func TestGatewayFailureReferences(t *testing.T) {
	t.Parallel()
	const origin = "https://platform.test"
	var output bytes.Buffer
	logger := logging.New(&output, "core", logging.Settings{})
	cfg := &config.Config{Identity: config.Identity{PublicBaseURL: origin, CORSAllowedOrigins: []string{origin}}}
	router := chi.NewRouter()
	router.Use(logging.HTTP(logger, true))
	mountApplicationGateway(router, cfg, middleware.AuthConfig{}, http.NotFoundHandler(), logger)
	gateway, err := matrixclient.NewGateway(nil, nil, origin, noHubOrigins{})
	require.NoError(t, err)
	router.With(entryCORS(cfg.Identity), gateway.Boundary).Get("/_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
		matrixclient.WriteError(w, matrixclient.MissingToken())
	})
	for _, tc := range []struct{ path, matrixClient, code string }{
		{actorForwardAuthPath, "", "UNAUTHENTICATED"},
		{"/_matrix/client/v3/sync", "", "M_MISSING_TOKEN"},
		{"/_matrix/client/v3/sync", "web", "M_MISSING_TOKEN"},
	} {
		output.Reset()
		r := httptest.NewRequest(http.MethodGet, origin+tc.path, nil)
		r.Header.Set("Origin", origin)
		r.Header.Set("Authorization", "malformed-auth-material")
		r.Header.Set("X-Alkemio-Client", tc.matrixClient)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		require.Equal(t, http.StatusUnauthorized, w.Code)
		id := w.Header().Get(logging.ErrorHeader)
		require.NoError(t, uuid.Validate(id))
		requestID := w.Header().Get(logging.RequestHeader)
		require.NoError(t, uuid.Validate(requestID))
		require.Contains(t, output.String(), `"httpRequestId":"`+requestID+`"`)
		for _, header := range []string{logging.RequestHeader, logging.ErrorHeader} {
			require.Contains(t, w.Header().Get("Access-Control-Expose-Headers"), http.CanonicalHeaderKey(header))
		}
		if tc.code == "M_MISSING_TOKEN" {
			require.JSONEq(t, `{"errcode":"M_MISSING_TOKEN","error":"missing access token"}`, w.Body.String())
		} else {
			require.JSONEq(t, `{"errors":[{"message":"Unauthenticated","extensions":{"code":"UNAUTHENTICATED","errorId":"`+id+`"}}]}`, w.Body.String())
		}
		require.Contains(t, output.String(), `"errorId":"`+id+`"`)
		require.Contains(t, output.String(), `"code":"`+tc.code+`"`)
		require.NotContains(t, output.String(), "malformed-auth-material")
	}
}

func TestLoginProxyOmitsProviderResponseFromLogs(t *testing.T) {
	// Serial: replaces the process's log output.
	const privateEmail = "private-person@example.test"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, wire, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = wire.WriteString(privateEmail + "\r\n")
		_ = wire.Flush()
	}))
	defer provider.Close()
	var legacy, structured bytes.Buffer
	original := log.Writer()
	log.SetOutput(&legacy)
	defer log.SetOutput(original)
	logger := logging.New(&structured, "core", logging.Settings{})
	proxy, err := loginBackoffProxy(provider.URL, app.LoginBackoff{}, logger)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	logging.HTTP(logger, false)(proxy).ServeHTTP(w, httptest.NewRequest(http.MethodGet, kratosLoginFlowPath, nil))
	require.Equal(t, http.StatusBadGateway, w.Code)
	id := w.Header().Get(logging.ErrorHeader)
	require.NoError(t, uuid.Validate(id))
	require.Contains(t, structured.String(), `"errorId":"`+id+`"`)
	require.NotContains(t, legacy.String()+structured.String(), privateEmail)
}

func TestOfferExchangePublicInputAndSessionResolution(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	grantTestOfferIssuer(t, f)
	ctx := t.Context()
	client := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Ping(ctx).Err())
	d := spacesRouterFixture(t)
	d.pool, d.rdb = f.pool, client
	const idle = 10 * time.Second
	sc := &middleware.SessionConfig{Store: redisadapter.NewStore(client, idle, idle),
		CookieName: "alkemio_session", Key: make([]byte, 32), IdleTTL: idle, GuestIdleTTL: idle, GuestAbsoluteTTL: time.Hour}
	d.sessionCfg = sc
	store := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())
	d.offerService = &app.OfferService{Repository: store, Sessions: sc.Store, Policy: session.Policy{GuestAbsoluteTTL: sc.GuestAbsoluteTTL}}
	d.offers = httpadapter.OfferExchangeHandler(d.offerService, buildAuthConfig(ctx, d.cfg, store, sc), d.logger)
	router, err := buildRouter(ctx, d)
	require.NoError(t, err)
	assertRefusal := func(t *testing.T, response *httptest.ResponseRecorder, code string) {
		t.Helper()
		ref := response.Header().Get("X-Error-ID")
		require.NoError(t, uuid.Validate(ref))
		require.JSONEq(t, `{"error":"`+code+`","errorId":"`+ref+`"}`, response.Body.String())
	}

	for _, test := range []struct {
		name, contentType, body, code string
		status                        int
	}{
		{"non-JSON media", "text/plain", `{}`, "invalid_content_type", http.StatusUnsupportedMediaType},
		{"malformed JSON", "application/json", `{"token":`, "invalid_offer", http.StatusBadRequest},
		{"extra JSON", "application/json; charset=utf-8", `{"token":"unused"} {}`, "invalid_offer", http.StatusBadRequest},
		{"missing bearer or alias", "application/json", `{}`, "invalid_offer", http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, httpadapter.OfferExchangeRoute, strings.NewReader(test.body))
			request.Header.Set("Content-Type", test.contentType)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, test.status, response.Code)
			assertRefusal(t, response, test.code)
			require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			require.Empty(t, response.Result().Cookies())
		})
	}

	_, err = f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	  VALUES($1,'space','allow_guests',ROW('boolean',true,NULL,NULL)::authz_scalar)
	  ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, f.space)
	require.NoError(t, err)
	var created struct {
		CreateOffer struct {
			ID         uuid.UUID
			OfferToken string
		}
	}
	require.Empty(t, f.call(t, f.admin, `mutation($id: UUID!) {
	  createOffer(target:$id, role:"guest-contributor", useLimit:1) { id offerToken }
	}`, map[string]any{"id": f.whiteboard}, &created))
	body := `{"token":"` + created.CreateOffer.OfferToken + `"}`
	first, guest := postOffer(t, router, body, nil)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	cookies := first.Result().Cookies()
	require.Len(t, cookies, 1)
	handle, ok := middleware.VerifySessionCookie(cookies[0].Value, sc.Key)
	require.True(t, ok)
	observer := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() {
		require.NoError(t, observer.Del(context.WithoutCancel(ctx), "alkemio:sid:"+handle).Err())
		require.NoError(t, observer.Close())
	})
	issued, err := sc.Store.Get(ctx, handle)
	require.NoError(t, err)
	// Age the real stored session past half its idle window without a wall-clock sleep.
	issued.CreatedAt -= int64(idle/time.Second)/2 + 1
	require.NoError(t, sc.Store.Update(ctx, handle, issued))
	reuse, reopened := postOffer(t, router, body, cookies[0])
	require.Equal(t, http.StatusOK, reuse.Code, reuse.Body.String())
	require.Equal(t, guest, reopened)
	renewed := reuse.Result().Cookies()
	require.Len(t, renewed, 1)
	require.Equal(t, cookies[0].Value, renewed[0].Value)
	require.Positive(t, renewed[0].MaxAge)
	current, err := sc.Store.Get(ctx, handle)
	require.NoError(t, err)
	require.Greater(t, current.LastExtendedAt, issued.CreatedAt)

	t.Run("expired guest cookie cannot redeem a live offer", func(t *testing.T) {
		var open struct {
			CreateOffer struct{ OfferToken string }
		}
		require.Empty(t, f.call(t, f.admin, `mutation($id: UUID!) {
		  createOffer(target:$id, role:"guest-contributor") { offerToken }
		}`, map[string]any{"id": f.whiteboard}, &open))
		liveBody := `{"token":"` + open.CreateOffer.OfferToken + `"}`
		minted, original := postOffer(t, router, liveBody, nil)
		require.Equal(t, http.StatusOK, minted.Code, minted.Body.String())
		expires := minted.Result().Cookies()
		require.Len(t, expires, 1)
		expiringHandle, valid := middleware.VerifySessionCookie(expires[0].Value, sc.Key)
		require.True(t, valid)
		key := "alkemio:sid:" + expiringHandle
		require.True(t, observer.PExpire(ctx, key, 10*time.Millisecond).Val())
		require.Eventually(t, func() bool { return observer.Exists(ctx, key).Val() == 0 },
			time.Second, 10*time.Millisecond)
		ended, _ := postOffer(t, router, liveBody, expires[0])
		require.Equal(t, http.StatusUnauthorized, ended.Code)
		assertRefusal(t, ended, "session_ended")
		cleared := ended.Result().Cookies()
		require.Len(t, cleared, 1)
		require.Negative(t, cleared[0].MaxAge)
		fresh, replacement := postOffer(t, router, liveBody, nil)
		require.Equal(t, http.StatusOK, fresh.Code, fresh.Body.String())
		newCookies := fresh.Result().Cookies()
		require.Len(t, newCookies, 1)
		newHandle, valid := middleware.VerifySessionCookie(newCookies[0].Value, sc.Key)
		require.True(t, valid)
		t.Cleanup(func() { _ = observer.Del(context.WithoutCancel(ctx), "alkemio:sid:"+newHandle).Err() })
		require.NotEqual(t, original.Actor, replacement.Actor)
	})

	require.NoError(t, client.Close())
	unavailable, _ := postOffer(t, router, body, renewed[0])
	require.Equal(t, http.StatusServiceUnavailable, unavailable.Code)
	assertRefusal(t, unavailable, "session_unavailable")
	require.Equal(t, middleware.SessionRetryAfter, unavailable.Header().Get("Retry-After"))
	require.Empty(t, unavailable.Result().Cookies(), "the browser keeps its valid cookie during the outage")
	_, err = redisadapter.NewStore(observer, idle, idle).Get(ctx, handle)
	require.NoError(t, err)
	var grants int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE granted_via=$1`, created.CreateOffer.ID).Scan(&grants))
	require.Equal(t, 1, grants)
}
