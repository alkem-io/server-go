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

func (sc *SessionConfig) ClearSessionCookie() *http.Cookie {
	return sc.SessionCookie("", -1)
}
