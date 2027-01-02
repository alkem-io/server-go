package http

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/session"
)

// downStore simulates a Redis outage: every operation fails with a wrapped
// infrastructure error (not ErrNotFound, not a tombstone).
type downStore struct{}

var errStoreDown = errors.New("session write: connection refused")

func (downStore) Create(context.Context, *session.Session) (string, error) {
	return "", errStoreDown
}
func (downStore) Get(context.Context, string) (*session.Session, error) { return nil, errStoreDown }
func (downStore) Renew(context.Context, string, int64) error            { return errStoreDown }
func (downStore) Update(context.Context, string, *session.Session) error {
	return errStoreDown
}
func (downStore) Destroy(context.Context, string, string) error { return errStoreDown }

// Spec edge case "Redis unavailable": session endpoints 503 (incl. callback
// at session-creation time — never the 400 page). A presented session whose
// store is unavailable stops the authenticated chain without clearing its cookie.
func TestRedisDegradation(t *testing.T) {
	const clientID = "alkemio-web-go"
	op := newStubOP(t)
	sc := &middleware.SessionConfig{
		Store:      downStore{},
		CookieName: "alkemio_session",
		Key:        mustDecode(key32()),
		IdleTTL:    time.Hour,
	}
	r := chi.NewRouter()
	deps := Deps{
		SecondFactorWays:   zeroSecondFactorWays,
		SecondFactorStatus: noSecondFactorRequirement, WakeActorSyncs: noSyncWake,
		Session:     sc,
		OIDC:        config.OIDC{IssuerURL: op.srv.URL, ClientID: clientID, RedirectURI: "http://localhost:3000/api/auth/oidc/callback", RefreshLeewayS: 30, HTTPTimeout: time.Second},
		PreAuthKey:  key32(),
		AbsoluteTTL: time.Hour,
		Logger:      zap.NewNop(),
	}
	if err := Routes(context.Background(), r, deps); err != nil {
		t.Fatalf("routes: %v", err)
	}
	var chainActor app.ActorContext
	r.Handle("/chain", middleware.Auth(middleware.AuthConfig{Session: sc, Resolve: sessionFixtureActor}, zap.NewNop(),
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			chainActor = app.ActorFrom(req.Context())
			w.WriteHeader(http.StatusOK)
		})))
	h := &bffHarness{t: t, op: op, srv: newServerForRouter(t, r), client: newBFFClient()}

	// Callback with a valid OIDC flow but a down store: 503, NOT the 400
	// page (contract §2 infrastructure split).
	cb := h.login("/")
	if cb.status != http.StatusServiceUnavailable {
		t.Fatalf("callback with store down: want 503, got %d", cb.status)
	}

	// Session-management endpoints answer 503 when a cookie is presented.
	cookie := sc.SessionCookie(middleware.SignSession("some-sid", sc.Key), 3600)
	for _, path := range []string{"/api/auth/oidc/id-token-hint", "/api/auth/oidc/refresh", "/api/auth/oidc/logout"} {
		req, _ := http.NewRequest(http.MethodGet, h.srv.URL+path, nil)
		req.AddCookie(cookie)
		resp, err := h.client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s with store down: want 503, got %d", path, resp.StatusCode)
		}
	}

	// The unavailable strategy must never turn a presented session into a logout.
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/chain", nil)
	req.AddCookie(cookie)
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || chainActor.Anonymous {
		t.Fatalf("chain must stop with 503: %d %+v", resp.StatusCode, chainActor)
	}
	if resp.Header.Get("Retry-After") != "5" || len(resp.Cookies()) != 0 {
		t.Fatalf("outage must keep the cookie and request retry: %v", resp.Header)
	}
}

func TestIDTokenHintLogging(t *testing.T) {
	var logs bytes.Buffer
	logger := logging.New(&logs, "core", logging.Settings{})
	sc := &middleware.SessionConfig{
		Store: downStore{}, CookieName: "alkemio_session", Key: mustDecode(key32()),
	}
	op := newStubOP(t)
	router := chi.NewRouter()
	router.Use(logging.HTTP(logger, false))
	require.NoError(t, Routes(t.Context(), router, Deps{
		SecondFactorWays: zeroSecondFactorWays, SecondFactorStatus: noSecondFactorRequirement, WakeActorSyncs: noSyncWake,
		Session: sc, OIDC: config.OIDC{IssuerURL: op.srv.URL, ClientID: "alkemio-web-go",
			RedirectURI: "http://localhost:3000/api/auth/oidc/callback", HTTPTimeout: time.Second},
		PreAuthKey: key32(), AbsoluteTTL: time.Hour, Logger: logger,
	}))

	const path = "/api/auth/oidc/id-token-hint"
	const otherPath = "/other-session-route"
	refuse := func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	}
	router.Get(otherPath, refuse)
	router.Post(path, refuse)

	anonymous := httptest.NewRecorder()
	router.ServeHTTP(anonymous, httptest.NewRequest(http.MethodGet, path, nil))
	require.Equal(t, http.StatusUnauthorized, anonymous.Code)
	require.Contains(t, anonymous.Body.String(), `"error":"unauthenticated"`)
	require.NotEmpty(t, anonymous.Header().Get(logging.ErrorHeader))
	require.NotContains(t, logs.String(), `"event":"request failed"`)
	require.Contains(t, logs.String(), `"event":"request completed"`)

	logs.Reset()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.AddCookie(sc.SessionCookie(middleware.SignSession("some-sid", sc.Key), 3600))
	unavailable := httptest.NewRecorder()
	router.ServeHTTP(unavailable, request)
	require.Equal(t, http.StatusServiceUnavailable, unavailable.Code)
	require.Contains(t, logs.String(), `"event":"request failed"`)
	require.Contains(t, logs.String(), `"code":"temporarily_unavailable"`)

	for _, control := range []struct{ method, route string }{
		{http.MethodGet, otherPath},
		{http.MethodPost, path},
	} {
		t.Run(control.method+" "+control.route, func(t *testing.T) {
			logs.Reset()
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(control.method, control.route, nil))
			require.Equal(t, http.StatusUnauthorized, response.Code)
			require.Contains(t, logs.String(), `"event":"request failed"`)
			require.Contains(t, logs.String(), `"code":"unauthenticated"`)
		})
	}
}
