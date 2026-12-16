package http

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// logoutAs sends the web client's logout request the way a browser marks it: a page navigation carries
// Sec-Fetch-Mode: navigate, the client's own check is a fetch.
func (h *bffHarness) logoutAs(mode string) httpResult {
	h.t.Helper()
	path := "/api/auth/oidc/logout?" + url.Values{"post_logout_redirect_uri": {"http://localhost:3000/logout"}}.Encode()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, h.srv.URL+path, nil)
	require.NoError(h.t, err)
	if mode != "" {
		req.Header.Set("Sec-Fetch-Mode", mode)
	}
	resp, err := h.client.Do(req)
	require.NoError(h.t, err)
	body, _ := io.ReadAll(resp.Body)
	require.NoError(h.t, resp.Body.Close())
	return httpResult{status: resp.StatusCode, header: resp.Header, body: string(body)}
}

// currentSID reads the session id the browser holds, so a test can end the session behind the browser's back.
func (h *bffHarness) currentSID() string {
	h.t.Helper()
	u, err := url.Parse(h.srv.URL + "/")
	require.NoError(h.t, err)
	for _, cookie := range h.client.Jar.Cookies(u) {
		if cookie.Name == h.sc.CookieName {
			sid, _, ok := strings.Cut(cookie.Value, ".")
			require.True(h.t, ok)
			return sid
		}
	}
	h.t.Fatal("no session cookie")
	return ""
}

// The account deletion walk: the deletion revokes the browser's session, the sign-out page's hint probe answers
// 401 and clears the cookie, and the page then navigates to the BFF logout. That navigation must land on the
// sign-out page again; a 204 would leave the browser on the "Signing off" spinner for good.
func TestLogoutNavigationAfterAccountDeletionReturnsToTheSignOutPage(t *testing.T) {
	h := newBFFHarness(t)
	h.login("/")
	require.NoError(t, h.store.Destroy(context.Background(), h.currentSID(), "revoked"))

	probe := h.get("/api/auth/oidc/id-token-hint")
	require.Equal(t, http.StatusUnauthorized, probe.status)
	require.Contains(t, probe.header.Get("Set-Cookie"), "Max-Age=0")

	logout := h.logoutAs("navigate")
	require.Equal(t, http.StatusFound, logout.status)
	require.Equal(t, "http://localhost:3000/logout", logout.header.Get("Location"))

	// Back on the sign-out page the client confirms with a fetch that nothing is left to end.
	require.Equal(t, http.StatusNoContent, h.logoutAs("cors").status)
}

// A logout that finds nothing to end answers by request mode, never by which way the session is missing: a fetch
// gets 204 ("nothing left to end", what the client's check waits for) and a navigation goes to the sign-out page.
func TestLogoutWithoutALiveSessionAnswersByRequestMode(t *testing.T) {
	ended := func(h *bffHarness) {
		h.login("/")
		require.NoError(t, h.store.Destroy(context.Background(), h.currentSID(), "revoked"))
	}
	forged := func(h *bffHarness) {
		u, err := url.Parse(h.srv.URL)
		require.NoError(t, err)
		forgery := &http.Cookie{Name: h.sc.CookieName, Value: "forged.signature", Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode}
		h.client.Jar.SetCookies(u, []*http.Cookie{forgery})
	}
	for name, arrange := range map[string]func(*bffHarness){"no cookie": func(*bffHarness) {}, "forged cookie": forged, "ended session": ended} {
		t.Run(name, func(t *testing.T) {
			for _, fetchMode := range []string{"cors", "same-origin", ""} {
				h := newBFFHarness(t)
				arrange(h)
				res := h.logoutAs(fetchMode)
				require.Equal(t, http.StatusNoContent, res.status, "mode %q", fetchMode)
				require.Empty(t, res.header.Get("Location"))
			}
			h := newBFFHarness(t)
			arrange(h)
			res := h.logoutAs("navigate")
			require.Equal(t, http.StatusFound, res.status)
			require.Equal(t, "http://localhost:3000/logout", res.header.Get("Location"))
		})
	}
}
