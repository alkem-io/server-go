package http

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"golang.org/x/oauth2"
	"golang.org/x/sync/singleflight"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/session"
)

// bffHandlers implements the five upstream-parity OIDC BFF endpoints.
type bffHandlers struct {
	oidc             *oidcClient
	sc               *middleware.SessionConfig
	preAuthKey       []byte
	absoluteTTL      time.Duration
	leeway           time.Duration // refresh dedup window (OIDC_REFRESH_LEEWAY_S)
	logger           *zap.Logger
	flights          singleflight.Group
	appHandoffs      session.AppHandoffStore
	appURLScheme     string // native app callback scheme of this deployment; empty disables app mode
	offers           *app.OfferService
	kratosCookieName string
	secondFactorWays func(context.Context, uuid.UUID) (int, error)
	secondFactor     func(context.Context, app.ActorContext, bool) (app.SecondFactorRequirement, error)
	wakeSyncs        func(context.Context, uuid.UUID) error
}

func randomHex() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// login — contract §1.
func (h *bffHandlers) login(w http.ResponseWriter, r *http.Request) {
	v := validateReturnTo(r.URL.Query().Get("returnTo"))
	if v.Rejected {
		h.logger.Warn("returnTo rejected", zap.String("reason", v.Reason))
	}
	state, err1 := randomHex()
	nonce, err2 := randomHex()
	if err1 != nil || err2 != nil {
		writeError(w, http.StatusInternalServerError, "internal_error")
		return
	}
	verifier := oauth2.GenerateVerifier()
	pre := preAuthState{
		State: state, Nonce: nonce, CodeVerifier: verifier, ReturnTo: v.Value,
	}
	challenges := r.URL.Query()["app_challenge"]
	if len(challenges) == 1 && r.Referer() == "" && h.appScheme(challenges[0]) != "" {
		pre.AppChallenge = challenges[0]
		h.clearAppBrowserKratosCookie(w)
	}
	cookie, err := newPreAuthCookie(&pre, h.preAuthKey, h.sc.CookieSecure)
	if err != nil {
		h.logger.Error("pre-auth cookie", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "internal_error")
		return
	}
	http.SetCookie(w, cookie)
	redirectOIDC(w, r, h.oidc.authURL(state, nonce, verifier))
}

// callback — contract §2. OIDC-flow failures → the sign-in landing
// (appSignInFailed); session-store failure → 503.
func (h *bffHandlers) callback(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, clearPreAuthCookie(h.sc.CookieSecure))
	q := r.URL.Query()
	pre, err := parsePreAuth(r, h.preAuthKey)
	var scheme string
	if err == nil {
		scheme = h.appScheme(pre.AppChallenge)
		if scheme != "" {
			h.clearAppBrowserKratosCookie(w)
		}
	}
	if errCode := q.Get("error"); errCode != "" {
		h.rejectCallback(w, r, scheme, "provider_error", errors.New(errCode))
		return
	}
	if err != nil {
		h.rejectCallback(w, r, scheme, "pre_auth_cookie", err)
		return
	}
	state := q.Get("state")
	if state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(pre.State)) != 1 {
		h.rejectCallback(w, r, scheme, "state_mismatch", nil)
		return
	}
	code := q.Get("code")
	if code == "" {
		h.rejectCallback(w, r, scheme, "code_missing", nil)
		return
	}
	token, claims, err := h.oidc.exchange(r.Context(), code, pre.CodeVerifier, pre.Nonce)
	if err != nil {
		h.rejectCallback(w, r, scheme, "exchange", err)
		return
	}

	// Always a FRESH sid — never derived from any inbound cookie
	// (session-fixation defense, contract §2).
	now := time.Now().Unix()
	sess := &session.Session{
		Sub:               claims.Sub,
		ActorID:           claims.ActorID,
		AccessToken:       token.AccessToken,
		IDToken:           claims.rawToken,
		RefreshToken:      token.RefreshToken,
		ExpiresAt:         token.Expiry.Unix(),
		AbsoluteExpiresAt: now + int64(h.absoluteTTL/time.Second),
		CreatedAt:         now,
		AuthenticatedAt:   claims.AuthenticatedAt,
		AMR:               claims.AMR,
		ClientID:          h.oidc.oauth.ClientID,
	}
	if claims.EmailVerified {
		sess.VerifiedEmail = strings.ToLower(claims.Email)
	}
	// Count at the shared browser/native authentication callback, before the
	// current guest can be retired or a replacement session can be issued.
	ways, err := h.secondFactorWays(r.Context(), claims.Sub)
	if err != nil {
		h.rejectCallback(w, r, scheme, "session_establish_failed", err)
		return
	}
	sess.AAL2, sess.SecondFactorWays = claims.ACR == "aal2", &ways
	if err := h.upgradeGuest(r, claims.ActorID); err != nil {
		h.logger.Error("guest upgrade failed", zap.Error(err))
		writeBFFError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	returnTo := validateReturnTo(pre.ReturnTo).Value
	if scheme != "" {
		h.createAppHandoff(w, r, scheme, session.AppHandoff{Bundle: *sess, Challenge: pre.AppChallenge, ReturnTo: returnTo})
		return
	}
	if err := h.establishSession(r.Context(), w, sess); err != nil {
		h.logger.Error("session create failed", zap.Error(err))
		writeBFFError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	h.logger.Info("session created",
		zap.String("sub", claims.Sub.String()), zap.String("actorID", claims.ActorID.String()))
	http.Redirect(w, r, returnTo, http.StatusFound) //nolint:gosec // same-origin-relative enforced by validateReturnTo
}

func writeBFFError(w http.ResponseWriter, status int, code string) {
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", middleware.SessionRetryAfter)
	}
	writeError(w, status, code)
}

func (h *bffHandlers) cookieMaxAge(sess *session.Session, now int64) int {
	maxAge := sess.AbsoluteExpiresAt - now
	if idle := int64(h.sc.IdleTTL / time.Second); maxAge > idle {
		maxAge = idle
	}
	return int(maxAge)
}

// currentSession reads the cookie + store for the session-management
// endpoints. status!=0 means "answer that status" (401 unauthenticated
// semantics include clearing stale cookies; 503 = store down).
func (h *bffHandlers) currentSession(w http.ResponseWriter, r *http.Request) (sid string, sess *session.Session, status int, errCode string) {
	cookie, err := r.Cookie(h.sc.CookieName)
	if err != nil {
		return "", nil, http.StatusUnauthorized, "unauthenticated"
	}
	sid, ok := middleware.VerifySessionCookie(cookie.Value, h.sc.Key)
	if !ok {
		h.sc.ClearSessionCookie(w, r)
		return "", nil, http.StatusUnauthorized, "unauthenticated"
	}
	sess, err = h.sc.Store.Get(r.Context(), sid)
	if err != nil {
		var term *session.TerminatedError
		switch {
		case errors.As(err, &term), errors.Is(err, domain.ErrNotFound):
			h.sc.ClearSessionCookie(w, r)
			return "", nil, http.StatusUnauthorized, "unauthenticated"
		default:
			h.logger.Warn("session store unavailable", zap.Error(err))
			return "", nil, http.StatusServiceUnavailable, "temporarily_unavailable"
		}
	}
	if time.Now().Unix() >= sess.AbsoluteExpiresAt {
		if derr := h.sc.Store.Destroy(r.Context(), sid, "absolute_ttl"); derr != nil {
			h.logger.Warn("session destroy failed", zap.Error(derr))
		}
		h.sc.ClearSessionCookie(w, r)
		return "", nil, http.StatusUnauthorized, "unauthenticated"
	}
	return sid, sess, 0, ""
}

// idTokenHint — contract §4, the client's probe (status code is the signal).
func (h *bffHandlers) idTokenHint(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	_, sess, status, errCode := h.currentSession(w, r)
	if status != 0 {
		writeBFFError(w, status, errCode)
		return
	}
	if sess.IDToken == "" {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	authenticatedAt := time.Unix(cmp.Or(sess.AuthenticatedAt, sess.CreatedAt), 0).UTC()
	requirement, err := h.secondFactor(r.Context(), app.ActorContext{
		Requester: sess.ActorID, Effective: sess.ActorID, KratosID: sess.Sub,
		Authentication: app.SessionInfo{Authenticated: true, AuthenticatedAt: &authenticatedAt, SignedInAt: &authenticatedAt,
			AAL2: sess.AAL2, SecondFactorWays: sess.SecondFactorWays},
	}, true)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		h.sc.ClearSessionCookie(w, r)
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		writeBFFError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"id_token": sess.IDToken, "second_factor_required": requirement.RefusedAt(time.Now())})
	}
}

// logout — contract §5.
func (h *bffHandlers) logout(w http.ResponseWriter, r *http.Request) {
	postLogout := r.URL.Query().Get("post_logout_redirect_uri")
	// LOCAL redirect rule: exact match with the derived default, else "/".
	localRedirect := defaultReturnTo
	if postLogout == h.oidc.postLogoutDefault {
		localRedirect = postLogout
	}
	cookie, err := h.logoutCookie(r)
	if err != nil {
		h.sc.ExpireHostOnlyCookie(w, h.kratosCookieName)
		logoutWithoutSession(w, r, localRedirect)
		return
	}

	sid, ok := middleware.VerifySessionCookie(cookie.Value, h.sc.Key)
	if !ok {
		h.expireBrowserSession(w)
		logoutWithoutSession(w, r, localRedirect)
		return
	}
	sess, err := h.sc.Store.Get(r.Context(), sid)
	if err != nil {
		var term *session.TerminatedError
		switch {
		case errors.As(err, &term), errors.Is(err, domain.ErrNotFound):
			h.expireBrowserSession(w)
			logoutWithoutSession(w, r, localRedirect)
		default:
			h.logger.Warn("session store unavailable", zap.Error(err))
			writeBFFError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		}
		return
	}
	if hint := r.URL.Query().Get("id_token_hint"); hint != "" &&
		subtle.ConstantTimeCompare([]byte(hint), []byte(sess.IDToken)) != 1 {
		writeError(w, http.StatusBadRequest, "invalid_id_token_hint")
		return
	}
	if err := h.sc.Store.Destroy(r.Context(), sid, "logout"); err != nil {
		h.logger.Warn("session destroy failed", zap.Error(err))
		writeBFFError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	h.expireBrowserSession(w)
	// An open sync stream of the session ends now, not at its next tick (#22); the session is gone either way.
	if err := h.wakeSyncs(r.Context(), sess.ActorID); err != nil {
		h.logger.Warn("waking the signed-out actor's syncs failed", zap.Error(err))
	}
	if sess.RefreshToken != "" {
		if err := h.oidc.revokeRefreshToken(r.Context(), sess.RefreshToken); err != nil {
			h.logger.Warn("ending the browser refresh grant failed", zap.Error(err))
		}
	}
	h.logger.Info("session ended", zap.String("sub", sess.Sub.String()))
	params := url.Values{"post_logout_redirect_uri": {cmp.Or(postLogout, h.oidc.postLogoutDefault)}}
	if sess.IDToken != "" {
		params.Set("id_token_hint", sess.IDToken)
	}
	redirectOIDC(w, r, h.oidc.endSessionURL(params))
}

// logoutCookie is the session cookie sign-out ends. A browser holding a stale host-only copy beside the domain one
// sends both, the stale one first; the live one is the one to end.
func (h *bffHandlers) logoutCookie(r *http.Request) (*http.Cookie, error) {
	cookies := r.CookiesNamed(h.sc.CookieName)
	if len(cookies) == 0 {
		return nil, http.ErrNoCookie
	}
	for _, cookie := range cookies[1:] {
		if sid, ok := middleware.VerifySessionCookie(cookie.Value, h.sc.Key); ok {
			if _, err := h.sc.Store.Get(r.Context(), sid); err == nil {
				return cookie, nil
			}
		}
	}
	return cookies[0], nil
}

// expireBrowserSession removes every copy of the session cookie a signing-out browser can hold, and the stale
// host-only Kratos cookie that Kratos's own logout, which clears only its domain cookie, leaves behind. Kratos's
// cookie is taken to share Core's cookie domain, as every deployment configures it; were Kratos's cookie host-only
// while Core's has a domain, this would expire the live Kratos cookie before Kratos could end its session.
func (h *bffHandlers) expireBrowserSession(w http.ResponseWriter) {
	h.sc.ExpireCookie(w, h.sc.CookieName)
	h.sc.ExpireHostOnlyCookie(w, h.kratosCookieName)
}

// logoutWithoutSession answers a logout that finds no live session to end, the
// same way whether the cookie is missing, forged or names a session that is
// already gone (ended elsewhere, or revoked when the account was deleted).
// The web client's own check is a fetch, for which 204 means "nothing left to
// end". A page navigation is sent to the local post-logout page instead: a 204
// answer to a navigation leaves the browser on the page it came from, so the
// sign-out page would wait forever.
func logoutWithoutSession(w http.ResponseWriter, r *http.Request, localRedirect string) {
	if r.Header.Get("Sec-Fetch-Mode") != "navigate" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, localRedirect, http.StatusFound) //nolint:gosec // exact-match-or-/ rule, contract §5
}

// endSession hands provider logout to Hydra. The platform browser ends its Core session at /api/auth/oidc/logout.
func (h *bffHandlers) endSession(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	hint := strings.TrimSpace(query.Get("id_token_hint"))
	if hint == "" {
		writeError(w, http.StatusBadRequest, "missing_id_token_hint")
		return
	}
	params := url.Values{"id_token_hint": {hint}}
	for _, key := range []string{"post_logout_redirect_uri", "state"} {
		if value := query.Get(key); value != "" {
			params.Set(key, value)
		}
	}
	redirectOIDC(w, r, h.oidc.endSessionURL(params))
}

// refreshOutcome is the singleflight-shared result (contract §3).
type refreshOutcome struct {
	status      int
	errCode     string // "" for 204
	clearCookie bool
}

// refresh — contract §3: 30 s dedup + per-sid single-flight + the
// transient/terminal split with tombstoned teardown.
func (h *bffHandlers) refresh(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(h.sc.CookieName)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "no_session")
		return
	}
	sid, ok := middleware.VerifySessionCookie(cookie.Value, h.sc.Key)
	if !ok {
		h.sc.ClearSessionCookie(w, r)
		writeError(w, http.StatusUnauthorized, "no_session")
		return
	}
	res, _, _ := h.flights.Do(sid, func() (any, error) {
		return h.doRefresh(r, sid), nil
	})
	out := res.(*refreshOutcome)
	if out.clearCookie {
		h.sc.ClearSessionCookie(w, r)
	}
	if out.status == http.StatusNoContent {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeBFFError(w, out.status, out.errCode)
}

//nolint:gocyclo // the upstream refresh state machine is one linear ladder
func (h *bffHandlers) doRefresh(r *http.Request, sid string) *refreshOutcome {
	ctx := r.Context()
	sess, err := h.sc.Store.Get(ctx, sid)
	if err != nil {
		return h.storeFailure(err)
	}
	now := time.Now().Unix()
	if now >= sess.AbsoluteExpiresAt {
		return &refreshOutcome{status: http.StatusUnauthorized, errCode: "no_session", clearCookie: true}
	}
	if sess.RefreshToken == "" {
		// Token-less but still-valid session = a guest (006-guest-access, S1):
		// no OIDC tokens to rotate, and it idle-renews via the cookie auth path.
		// It must NOT be terminated here — report success and leave it intact
		// (a failed/empty refresh wrongly clearing the cookie would log the
		// guest out mid-visit).
		return &refreshOutcome{status: http.StatusNoContent}
	}
	// Back-to-back dedup: a rotation within the leeway window is shared.
	if sess.LastRefreshedAt != 0 && now-sess.LastRefreshedAt < int64(h.leeway/time.Second) {
		return &refreshOutcome{status: http.StatusNoContent}
	}

	token, err := h.oidc.refresh(ctx, sess.RefreshToken)
	if err != nil {
		return h.refreshFailed(ctx, sid, sess, err)
	}
	claims, err := h.oidc.refreshIdentity(ctx, token, sess.Sub)
	if err != nil {
		if derr := h.sc.Store.Destroy(ctx, sid, "refresh_invalid_id_token"); derr != nil {
			h.logger.Warn("session destroy failed", zap.Error(derr))
		}
		return &refreshOutcome{status: http.StatusUnauthorized, errCode: "session_terminated", clearCookie: true}
	}
	sess.AccessToken = token.AccessToken
	if token.RefreshToken != "" {
		sess.RefreshToken = token.RefreshToken // rotation
	}
	sess.VerifiedEmail = ""
	if claims != nil {
		sess.IDToken = claims.rawToken
		if claims.EmailVerified {
			sess.VerifiedEmail = strings.ToLower(claims.Email)
		}
	}
	sess.ExpiresAt = token.Expiry.Unix()
	sess.LastRefreshedAt = now
	if err := h.sc.Store.Update(ctx, sid, sess); err != nil {
		out := h.storeFailure(err)
		if out.clearCookie {
			h.revokeOrphanedGrant(ctx, sess)
		}
		return out
	}
	h.logger.Info("session refresh rotated", zap.String("sub", sess.Sub.String()))
	return &refreshOutcome{status: http.StatusNoContent}
}

// revokeOrphanedGrant revokes at the issuer the refresh token a rotation just obtained for a session that was torn down
// while the rotation was in flight, so no live grant outlives a logout. It is best effort and never changes the answer:
// a failure is logged, and runs on a context that outlives the request.
func (h *bffHandlers) revokeOrphanedGrant(ctx context.Context, sess *session.Session) {
	if err := h.oidc.revokeRefreshToken(ctx, sess.RefreshToken); err != nil {
		h.logger.Warn("revoking the grant of a session destroyed during refresh failed",
			zap.String("sub", sess.Sub.String()), zap.Error(err))
	}
}

// storeFailure is the refresh answer to a failed session read or write: a session that was torn down or expired, even
// while this refresh was in flight, is 401 and clears the cookie; an unreachable store is 503.
func (h *bffHandlers) storeFailure(err error) *refreshOutcome {
	var term *session.TerminatedError
	switch {
	case errors.As(err, &term):
		return &refreshOutcome{status: http.StatusUnauthorized, errCode: "session_terminated", clearCookie: true}
	case errors.Is(err, domain.ErrNotFound):
		return &refreshOutcome{status: http.StatusUnauthorized, errCode: "no_session", clearCookie: true}
	}
	h.logger.Warn("session store unavailable", zap.Error(err))
	return &refreshOutcome{status: http.StatusServiceUnavailable, errCode: "temporarily_unavailable"}
}

func (h *bffHandlers) refreshFailed(ctx context.Context, sid string, sess *session.Session, err error) *refreshOutcome {
	code, terminal := classifyRefreshError(err)
	if !terminal {
		// A concurrent logout or expiry may have ended the session while Hydra was answering.
		if _, readErr := h.sc.Store.Get(ctx, sid); readErr != nil {
			return h.storeFailure(readErr)
		}
		h.logger.Warn("session refresh temporarily unavailable", zap.String("errorCode", code))
		return &refreshOutcome{status: http.StatusServiceUnavailable, errCode: "temporarily_unavailable"}
	}
	if derr := h.sc.Store.Destroy(ctx, sid, "refresh_"+code); derr != nil {
		h.logger.Warn("session destroy failed", zap.Error(derr))
	}
	h.logger.Warn("session refresh grant refused",
		zap.String("errorCode", code), zap.String("sub", sess.Sub.String()))
	return &refreshOutcome{status: http.StatusUnauthorized, errCode: "session_terminated", clearCookie: true}
}

func (h *bffHandlers) upgradeGuest(r *http.Request, user uuid.UUID) error {
	cookies := r.CookiesNamed(h.sc.CookieName)
	if len(cookies) != 1 {
		return nil
	}
	handle, ok := middleware.VerifySessionCookie(cookies[0].Value, h.sc.Key)
	if !ok {
		return nil
	}
	return h.offers.UpgradeGuest(r.Context(), handle, user)
}
