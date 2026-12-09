package http

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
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
		SecondFactorStatus: noSecondFactorRequirement,
		Session:            sc,
		OIDC:               config.OIDC{IssuerURL: op.srv.URL, ClientID: clientID, RedirectURI: "http://localhost:3000/api/auth/oidc/callback", RefreshLeewayS: 30, HTTPTimeout: time.Second},
		PreAuthKey:         key32(),
		AbsoluteTTL:        time.Hour,
		Logger:             zap.NewNop(),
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
