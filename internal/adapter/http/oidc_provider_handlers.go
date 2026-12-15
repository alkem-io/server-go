package http

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// oidcProviderHandlers are Hydra's login/consent/logout challenge URLs and its token hook.
// Parsing only; app.OIDCProvider decides.
type oidcProviderHandlers struct {
	svc              *app.OIDCProvider
	logger           *zap.Logger
	matrixAccount    string
	sc               *middleware.SessionConfig
	kratosCookieName string
}

// failed answers a browser navigation that cannot proceed. A login or consent challenge the provider no longer has
// lands on the sign-in screen, where the person can start again; anything else is a
// plain-text error page.
func (h *oidcProviderHandlers) failed(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, app.ErrChallengeGone):
		h.logger.Info("oidc challenge gone, redirected to sign-in")
		http.Redirect(w, r, appSignInFailed, http.StatusFound)
	case errors.Is(err, domain.ErrNotFound):
		http.Error(w, "invalid_challenge", http.StatusBadRequest)
	default:
		h.logger.Error("oidc challenge failed", zap.String("path", r.URL.Path), zap.Error(err))
		http.Error(w, "temporarily_unavailable", http.StatusServiceUnavailable)
	}
	return true
}

// login, consent and logout redirect to Hydra's own redirect_to or the configured Kratos login URL, and login and
// consent to the fixed sign-in landing — never to a request-chosen host.
//
// Kratos reads the first session cookie it is sent. A stale host-only Kratos cookie kept from before the cookie domain
// was configured comes first and hides the live one, so the browser would be sent back to sign in again and again.
// Expiring that copy here lets the next pass through this step see the live session.
func (h *oidcProviderHandlers) login(w http.ResponseWriter, r *http.Request) {
	h.sc.ExpireShadowingCookie(w, r, h.kratosCookieName)
	to, err := h.svc.Login(r.Context(), r.URL.Query().Get("login_challenge"), r.Header.Get("Cookie"))
	if !h.failed(w, r, err) {
		redirectOIDC(w, r, to)
	}
}

func (h *oidcProviderHandlers) consent(w http.ResponseWriter, r *http.Request) {
	to, err := h.svc.Consent(r.Context(), r.URL.Query().Get("consent_challenge"))
	if !h.failed(w, r, err) {
		redirectOIDC(w, r, to)
	}
}

func (h *oidcProviderHandlers) logout(w http.ResponseWriter, r *http.Request) {
	to, err := h.svc.Logout(r.Context(), r.URL.Query().Get("logout_challenge"))
	if !h.failed(w, r, err) {
		redirectOIDC(w, r, to)
	}
}

func redirectOIDC(w http.ResponseWriter, r *http.Request, target string) {
	target = strings.TrimSpace(target)
	if oidcRedirectTarget(target, "") == nil {
		http.Error(w, "invalid redirect target", http.StatusBadGateway)
		return
	}
	http.Redirect(w, r, target, http.StatusFound) //nolint:gosec // validated provider or config target
}

func oidcRedirectTarget(target, host string) *url.URL {
	target = strings.TrimSpace(target)
	u, err := url.Parse(target)
	if err != nil || target == "" || strings.HasPrefix(target, "//") || strings.Contains(target, `\`) {
		return nil
	}
	if u.Scheme == "" && u.Host == "" && host == "" {
		return u
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (host != "" && !strings.EqualFold(u.Host, host)) {
		return nil
	}
	return u
}

const maxRegistrationBytes = 64 << 10

func (h *oidcProviderHandlers) register(w http.ResponseWriter, r *http.Request) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRegistrationBytes))
	decoder.DisallowUnknownFields()
	var in *app.ClientRegistration
	if err := decoder.Decode(&in); err != nil || in == nil {
		writeError(w, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	out, err := h.svc.Register(r.Context(), in)
	switch {
	case err == nil:
		writeJSON(w, http.StatusCreated, out)
	case errors.Is(err, app.ErrNotAdmitted):
		writeError(w, http.StatusBadRequest, "invalid_client_metadata")
	case errors.Is(err, domain.ErrConflict):
		h.logger.Error("oidc registration client differs from its declaration", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "server_error")
	default:
		h.logger.Error("oidc registration unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
	}
}

func (h *oidcProviderHandlers) authMetadata(w http.ResponseWriter, r *http.Request) {
	metadata, err := h.svc.AuthMetadata(r.Context())
	if err != nil {
		h.logger.Error("matrix OIDC metadata unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	if h.matrixAccount != "" {
		metadata["account_management_uri"] = h.matrixAccount
		metadata["account_management_actions_supported"] = []string{matrixDeviceListAction, matrixDeviceViewAction, matrixDeviceDeleteAction}
	}
	writeJSON(w, http.StatusOK, metadata)
}

// hook answers 204 (keep the session's claims), 200 with updated claims, or 403 to deny the exchange
// (Hydra then refuses it without rotating).
func (h *oidcProviderHandlers) hook(w http.ResponseWriter, r *http.Request) {
	var in app.HydraHookRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	out, err := h.svc.Hook(app.WithServiceCaller(r.Context()), &in)
	switch {
	case err == nil && out == nil:
		w.WriteHeader(http.StatusNoContent)
	case err == nil:
		writeJSON(w, http.StatusOK, hookSession{Session: out})
	case errors.Is(err, app.ErrTokenDenied):
		writeError(w, http.StatusForbidden, "access_denied")
	default:
		h.logger.Error("token hook failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "server_error")
	}
}

type hookSession struct {
	Session *app.HydraSessionIn `json:"session"`
}
