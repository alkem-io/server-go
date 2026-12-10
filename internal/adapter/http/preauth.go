package http

import (
	"fmt"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Pre-auth state: the login→callback hop carries
// state/nonce/PKCE-verifier/returnTo in ONE HS256 JWS cookie — upstream
// name, path-scoped to the OIDC endpoints. It lives 30 minutes, the same as
// Hydra's default login/consent request (unset in every deployment). Core
// issues the cookie first, and a sign-in still needs a valid provider flow.
// Element Classic SSO signs its browser state for the same lifetime; the
// native handoff's one-use code keeps its own 60 seconds.
const (
	preAuthCookieName = "alkemio_oidc_pre_auth"
	preAuthPath       = "/api/auth/oidc"
	preAuthTTL        = 30 * time.Minute
)

type preAuthState struct {
	State        string `json:"state"`
	Nonce        string `json:"nonce"`
	CodeVerifier string `json:"code_verifier"`
	ReturnTo     string `json:"returnTo"`
	AppChallenge string `json:"app_challenge,omitempty"`
	jwt.RegisteredClaims
}

func newPreAuthCookie(s *preAuthState, key []byte, secure bool) (*http.Cookie, error) {
	now := time.Now()
	s.IssuedAt = jwt.NewNumericDate(now)
	s.ExpiresAt = jwt.NewNumericDate(now.Add(preAuthTTL))
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, s).SignedString(key)
	if err != nil {
		return nil, fmt.Errorf("pre-auth sign: %w", err)
	}
	return &http.Cookie{ //nolint:gosec // HttpOnly+SameSite set; Secure is config-driven (dev=false) — upstream parity
		Name:     preAuthCookieName,
		Value:    signed,
		Path:     preAuthPath,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
		MaxAge:   int(preAuthTTL / time.Second),
	}, nil
}

func parsePreAuth(r *http.Request, key []byte) (*preAuthState, error) {
	cookie, err := r.Cookie(preAuthCookieName)
	if err != nil {
		return nil, fmt.Errorf("pre-auth cookie missing: %w", err)
	}
	s := &preAuthState{}
	if _, err := jwt.ParseWithClaims(cookie.Value, s, func(*jwt.Token) (any, error) { return key, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithExpirationRequired(),
	); err != nil {
		return nil, fmt.Errorf("pre-auth verify: %w", err)
	}
	return s, nil
}

func clearPreAuthCookie(secure bool) *http.Cookie {
	return &http.Cookie{ //nolint:gosec // clearing cookie; attrs mirror the issuing site
		Name: preAuthCookieName, Value: "", Path: preAuthPath,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: secure, MaxAge: -1,
	}
}
