package http

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/session"
)

// A guest session (006) carries no refresh token. Hitting /refresh must NOT
// terminate it (S1): the session is valid (within its absolute TTL) and
// idle-renews via the cookie path, so /refresh is a 204 no-op that leaves the
// session intact — never a 401 that clears the cookie and logs the guest out.
func TestGuestSessionRefreshShortCircuits(t *testing.T) {
	h := newBFFHarness(t)
	now := time.Now().Unix()
	sid, err := h.store.Create(context.Background(), &session.Session{
		ActorID:           uuid.New(), // a real guest actor id (not nil)
		ExpiresAt:         now + 3600,
		AbsoluteExpiresAt: now + 7200,
		CreatedAt:         now,
		// RefreshToken deliberately empty — this is a guest, not an OIDC session.
	})
	if err != nil {
		t.Fatalf("seed guest session: %v", err)
	}

	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/api/auth/oidc/refresh", nil)
	//nolint:gosec // a request cookie in a test; Secure/HttpOnly/SameSite are response-side attributes
	req.AddCookie(&http.Cookie{Name: h.sc.CookieName, Value: middleware.SignSession(sid, h.sc.Key)})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("token-less refresh: got %d, want 204 (a guest session must not be terminated)", resp.StatusCode)
	}
	for _, c := range resp.Cookies() {
		if c.Name == h.sc.CookieName && (c.MaxAge < 0 || c.Value == "") {
			t.Fatal("guest session cookie was cleared by /refresh")
		}
	}
	// The session must still be alive — not destroyed, not tombstoned.
	if _, err := h.store.Get(context.Background(), sid); err != nil {
		t.Fatalf("guest session must survive /refresh, got: %v", err)
	}
}
