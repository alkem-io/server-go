package middleware

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strings"
)

// The session cookie value is `<sid>.<base64url(HMAC-SHA256(sid, key))>` —
// own compact format: no express-session byte compatibility,
// sessions are never shared with the old server. Name and attributes keep
// upstream parity.

func SignSession(sid string, key []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(sid))
	return sid + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// VerifySessionCookie returns the sid when the value carries a valid
// signature; tampered or malformed values verify false (treated as
// unauthenticated, cookie cleared — spec edge case).
func VerifySessionCookie(value string, key []byte) (string, bool) {
	sid, sig, ok := strings.Cut(value, ".")
	if !ok || sid == "" {
		return "", false
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(sid))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtleCompare(sig, want) {
		return sid, true
	}
	return "", false
}

func subtleCompare(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}

// SessionCookie builds the session cookie (HttpOnly, SameSite=Lax, Path=/,
// Secure per config). maxAge seconds; ≤0 clears.
func (sc *SessionConfig) SessionCookie(value string, maxAge int) *http.Cookie {
	c := &http.Cookie{ //nolint:gosec // HttpOnly+SameSite set below; Secure is config-driven (dev=false)
		Name:     sc.CookieName,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   sc.CookieSecure,
		MaxAge:   maxAge,
	}
	if sc.CookieDomain != "" {
		c.Domain = sc.CookieDomain
	}
	return c
}

// A browser that received a cookie before a cookie domain was configured still
// holds it as a host-only cookie. Per RFC 6265 that copy and the one set at the
// domain are two cookies with the same name, and the browser sends both. Nothing
// issues the host-only copy once a domain is configured, so the helpers below
// expire it wherever this host clears the cookie. Without a configured domain
// the only copy is the host-only one and they behave as before.

// ClearSessionCookie answers a request whose session cookie is unusable. See
// ClearCookie.
func (sc *SessionConfig) ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	sc.ClearCookie(w, r, sc.CookieName)
}

// ClearCookie answers a request whose named cookie is unusable. When the
// request carries a stale host-only copy beside the domain one, only the
// host-only copy is expired, so a domain cookie issued since keeps working;
// otherwise every copy is expired.
func (sc *SessionConfig) ClearCookie(w http.ResponseWriter, r *http.Request, name string) {
	if !sc.ExpireShadowingCookie(w, r, name) {
		sc.ExpireCookie(w, name)
	}
}

// ExpireCookie expires every copy of the named cookie this host can hold: the
// one at the configured domain and the host-only one.
func (sc *SessionConfig) ExpireCookie(w http.ResponseWriter, name string) {
	c := sc.SessionCookie("", -1) //nolint:gosec // SessionCookie sets HttpOnly and SameSite; Secure is config-driven (dev=false)
	c.Name = name
	http.SetCookie(w, c)
	sc.ExpireHostOnlyCookie(w, name)
}

// ExpireShadowingCookie expires the host-only copy of the named cookie when a
// cookie domain is configured and the request carries the cookie more than
// once, and reports whether it did. The domain copy is left alone.
func (sc *SessionConfig) ExpireShadowingCookie(w http.ResponseWriter, r *http.Request, name string) bool {
	if sc.CookieDomain == "" || sessionCookieCount(r, name) < 2 {
		return false
	}
	sc.ExpireHostOnlyCookie(w, name)
	return true
}

// ExpireHostOnlyCookie expires the host-only copy of the named cookie when a
// cookie domain is configured; without one it writes nothing, because the
// host-only copy is then the live cookie.
func (sc *SessionConfig) ExpireHostOnlyCookie(w http.ResponseWriter, name string) {
	if sc.CookieDomain == "" || name == "" {
		return
	}
	c := sc.SessionCookie("", -1) //nolint:gosec // SessionCookie sets HttpOnly and SameSite; Secure is config-driven (dev=false)
	c.Name, c.Domain = name, ""
	http.SetCookie(w, c)
}
