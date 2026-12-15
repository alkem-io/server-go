package http

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/session"
)

const appVerifierHeader = "X-Alkemio-App-Verifier"

const appSignInFailed = "/login?app_signin=failed"

var appChallengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func (h *bffHandlers) appScheme(challenge string) string {
	if h.appHandoffs == nil || !appChallengePattern.MatchString(challenge) {
		return ""
	}
	return h.appURLScheme
}

// appURLSchemeFor is the closed map from the public host to the native app's registered callback scheme.
// The session cookie domain cannot select it: a single-origin deployment issues host-only cookies and sets none.
func appURLSchemeFor(publicOrigin string) string {
	u, err := url.Parse(publicOrigin)
	if err != nil {
		return ""
	}
	switch strings.ToLower(u.Hostname()) {
	case "alkem.io":
		return "io.alkem.app"
	case "sandbox-alkem.io":
		return "io.alkem.app.sandbox"
	default:
		return ""
	}
}

func (h *bffHandlers) clearAppBrowserKratosCookie(w http.ResponseWriter) {
	h.sc.ExpireCookie(w, h.kratosCookieName)
}

func (h *bffHandlers) rejectCallback(w http.ResponseWriter, r *http.Request, scheme, reason string, err error) {
	if scheme == "" {
		if reason == "session_establish_failed" {
			h.logger.Warn("second-factor way count unavailable", zap.Error(err))
			writeBFFError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
			return
		}
		h.logger.Warn("oidc callback rejected", zap.String("reason", reason), zap.Error(err))
		http.Redirect(w, r, appSignInFailed, http.StatusFound)
		return
	}
	switch {
	case errors.Is(err, errIDTokenNonceMismatch):
		reason = "nonce_mismatch"
	case reason == "provider_error" || reason == "code_missing" || reason == "exchange":
		reason = "token_exchange_failed"
	}
	h.logger.Warn("app oidc callback rejected", zap.String("reason", reason))
	appCallback(w, r, scheme, "error", reason)
}

func appCallback(w http.ResponseWriter, r *http.Request, scheme, field, value string) {
	target := url.URL{Scheme: scheme, OmitHost: true, Path: "/auth/callback", RawQuery: url.Values{field: {value}}.Encode()}
	http.Redirect(w, r, target.String(), http.StatusFound) //nolint:gosec // scheme is selected from the closed legacy map
}

func (h *bffHandlers) createAppHandoff(w http.ResponseWriter, r *http.Request, scheme string, handoff session.AppHandoff) {
	code, err := h.appHandoffs.Put(r.Context(), handoff)
	if err != nil {
		h.rejectCallback(w, r, scheme, "handoff_store_failed", err)
		return
	}
	appCallback(w, r, scheme, "code", code)
}

func (h *bffHandlers) redeemAppHandoff(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.appHandoffs == nil {
		h.rejectHandoff(w, r, "handoff_store_unavailable")
		return
	}
	record, err := h.appHandoffs.Take(r.Context(), r.URL.Query().Get("code"))
	if err != nil {
		reason := "handoff_store_unavailable"
		if errors.Is(err, domain.ErrNotFound) {
			reason = "code_unknown_or_expired"
		}
		h.rejectHandoff(w, r, reason)
		return
	}
	verifier := r.Header.Values(appVerifierHeader)
	if len(verifier) != 1 || verifier[0] == "" {
		h.rejectHandoff(w, r, "verifier_missing")
		return
	}
	digest := sha256.Sum256([]byte(verifier[0]))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	if subtle.ConstantTimeCompare([]byte(challenge), []byte(record.Challenge)) != 1 {
		h.rejectHandoff(w, r, "verifier_mismatch")
		return
	}
	if err := h.establishSession(r.Context(), w, &record.Bundle); err != nil {
		h.rejectHandoff(w, r, "session_establish_failed")
		return
	}
	http.Redirect(w, r, validateReturnTo(record.ReturnTo).Value, http.StatusFound) //nolint:gosec // same-origin-relative return path
}

func (h *bffHandlers) rejectHandoff(w http.ResponseWriter, r *http.Request, reason string) {
	h.logger.Warn("app handoff refused", zap.String("reason", reason))
	http.Redirect(w, r, appSignInFailed, http.StatusFound)
}

func (h *bffHandlers) establishSession(ctx context.Context, w http.ResponseWriter, sess *session.Session) error {
	maxAge := h.cookieMaxAge(sess, time.Now().Unix())
	if maxAge <= 0 {
		return errors.New("session expired before establishment")
	}
	sid, err := h.sc.Store.Create(ctx, sess)
	if err != nil {
		return err
	}
	// A stale host-only copy kept from before the cookie domain was configured would sit beside the new cookie and
	// make the first request after sign-in unauthenticated. It is expired before the new cookie is set: a browser
	// that treats the configured domain as host-only (localhost) reads both as one cookie, and the later header wins.
	h.sc.ExpireHostOnlyCookie(w, h.sc.CookieName)
	http.SetCookie(w, h.sc.SessionCookie(middleware.SignSession(sid, h.sc.Key), maxAge))
	return nil
}
