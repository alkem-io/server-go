package middleware

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/session"
)

type SessionResolver struct {
	config AuthConfig
}

func NewSessionResolver(cfg AuthConfig) SessionResolver {
	return SessionResolver{config: cfg}
}

// Resolve shares cookie verification, store validity and idle renewal; the mount chooses its response policy.
func (r SessionResolver) Resolve(ctx context.Context, request *http.Request) app.SessionResolution {
	sc := r.config.Session
	if sc == nil {
		return app.SessionResolution{State: app.SessionAbsent}
	}
	sid, state := requestSessionID(request, sc)
	if state != app.SessionValid {
		return app.SessionResolution{State: state}
	}
	return r.resolveHandle(ctx, sid, true)
}

// Recheck resolves an admitted session again by its handle, without renewing it (#22): an open stream cannot reissue
// the cookie, so the renewal falls to its reconnect's admission, from RenewAt on.
func (r SessionResolver) Recheck(ctx context.Context, handle string) app.SessionResolution {
	return r.resolveHandle(ctx, handle, false)
}

func (r SessionResolver) resolveHandle(ctx context.Context, handle string, renew bool) app.SessionResolution {
	cfg := r.config
	sc := cfg.Session
	if sc == nil || handle == "" {
		return app.SessionResolution{State: app.SessionInvalid}
	}
	if sc.Store == nil {
		return app.SessionResolution{State: app.SessionUnavailable, Err: fmt.Errorf("session store is not configured")}
	}
	sess, err := sc.Store.Get(ctx, handle)
	if err != nil {
		return sessionFailure(err)
	}
	if !sess.LiveAt(time.Now()) {
		return app.SessionResolution{State: app.SessionInvalid}
	}
	renewed := false
	if renew {
		if sess, renewed, err = sc.extendSession(ctx, handle, sess); err != nil {
			return sessionFailure(err)
		}
	}
	now := time.Now()
	if !sess.LiveAt(now) {
		return app.SessionResolution{State: app.SessionInvalid}
	}
	authentication := app.SessionInfo{Authenticated: true, AuthMethods: append([]string{}, sess.AMR...), AAL2: sess.AAL2, SecondFactorWays: sess.SecondFactorWays}
	if sess.Sub != uuid.Nil && sess.CreatedAt > 0 {
		issued := time.Unix(sess.CreatedAt, 0).UTC()
		authentication.IssuedAt = &issued
		age := now.Sub(issued)
		authentication.Fresh = sc.PrivilegedSessionMaxAge > 0 && age >= 0 && age <= sc.PrivilegedSessionMaxAge
		authenticatedAt := time.Unix(cmp.Or(sess.AuthenticatedAt, sess.CreatedAt), 0).UTC()
		authentication.AuthenticatedAt = &authenticatedAt
		authentication.SignedInAt = &authenticatedAt
	}
	actor, err := cfg.resolve(ctx, sess.ActorID, sess.Sub, authentication)
	if err != nil {
		return sessionFailure(err)
	}
	actor.Authentication = authentication
	actor.VerifiedEmail = sess.VerifiedEmail
	absolute := time.Unix(sess.AbsoluteExpiresAt, 0).UTC()
	expires := sess.ValidUntil
	result := app.SessionResolution{State: app.SessionValid, Actor: actor, SessionID: handle, ExpiresAt: expires, AbsoluteExpiresAt: absolute,
		RenewAt: sc.renewalDue(sess)}
	if renewed {
		result.Renewal = &app.SessionRenewal{Value: SignSession(handle, sc.Key), ExpiresAt: expires}
	}
	return result
}

func requestSessionID(r *http.Request, cfg *SessionConfig) (string, app.SessionState) {
	cookies := r.CookiesNamed(cfg.CookieName)
	present := sessionCookieCount(r, cfg.CookieName)
	if present == 0 {
		return "", app.SessionAbsent
	}
	if present != 1 || len(cookies) != 1 {
		return "", app.SessionInvalid
	}
	sid, ok := VerifySessionCookie(cookies[0].Value, cfg.Key)
	if !ok {
		return "", app.SessionInvalid
	}
	return sid, app.SessionValid
}

func sessionCookieCount(r *http.Request, name string) int {
	var count int
	for _, header := range r.Header.Values("Cookie") {
		for _, field := range strings.Split(header, ";") {
			key, _, _ := strings.Cut(strings.TrimSpace(field), "=")
			if key == name {
				count++
			}
		}
	}
	return count
}

func (r SessionResolver) ApplyRenewal(w http.ResponseWriter, renewal app.SessionRenewal) {
	maxAge := int((time.Until(renewal.ExpiresAt) + time.Second - 1) / time.Second)
	http.SetCookie(w, r.config.Session.SessionCookie(renewal.Value, maxAge))
}

func sessionFailure(err error) app.SessionResolution {
	if errors.Is(err, app.ErrUnauthenticated) {
		return app.SessionResolution{State: app.SessionInvalid, Err: err}
	}
	if errors.Is(err, app.ErrSecondFactorRequired) {
		return app.SessionResolution{State: app.SessionSecondFactorRequired, Err: err}
	}
	var terminated *session.TerminatedError
	if errors.As(err, &terminated) {
		return app.SessionResolution{State: app.SessionInvalid}
	}
	if errors.Is(err, domain.ErrNotFound) {
		return app.SessionResolution{State: app.SessionAbsent}
	}
	return app.SessionResolution{State: app.SessionUnavailable, Err: err}
}

// renewalDue is the first instant an admission extends the session: the second after half its idle window has passed
// since the last extension.
func (sc *SessionConfig) renewalDue(sess *session.Session) time.Time {
	last := sess.LastExtendedAt
	if last == 0 {
		last = sess.CreatedAt
	}
	idle := sc.IdleTTL
	if sess.Sub == uuid.Nil {
		idle = sc.GuestIdleTTL
	}
	return time.Unix(last+int64(idle/time.Second)/2+1, 0)
}

func (sc *SessionConfig) extendSession(ctx context.Context, sid string, sess *session.Session) (*session.Session, bool, error) {
	now := time.Now().Unix()
	if now < sc.renewalDue(sess).Unix() {
		return sess, false, nil
	}
	if err := sc.Store.Renew(ctx, sid, now); err != nil {
		return nil, false, err
	}
	sess, err := sc.Store.Get(ctx, sid)
	return sess, true, err
}

const SessionRetryAfter = "5"

// StatusClientClosedRequest answers a request whose client left before it was admitted (nginx's 499): nobody reads
// the answer, and a store that saw only the cancellation did not fail.
const StatusClientClosedRequest = 499

// writeSessionFailure answers a session or bearer resolution that did not complete, logging what failed.
func writeSessionFailure(w http.ResponseWriter, r *http.Request, logger *zap.Logger, message string, err error) {
	if errors.Is(r.Context().Err(), context.Canceled) {
		w.WriteHeader(StatusClientClosedRequest)
		return
	}
	logging.LoggerOr(r.Context(), logger).Warn(message, logging.ErrorDetails(err))
	writeSessionUnavailable(w)
}

func writeSessionUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", SessionRetryAfter)
	writeAdmissionError(w, http.StatusServiceUnavailable, "SESSION_STORE_UNAVAILABLE", "Session store unavailable")
}

func writeUnauthenticated(w http.ResponseWriter) {
	writeAdmissionError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Unauthenticated")
}

func writeAdmissionError(w http.ResponseWriter, status int, code, message string) {
	id := logging.ErrorID(w, code)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]any{"message": message, "extensions": map[string]any{"code": code, "errorId": id}}}})
}
