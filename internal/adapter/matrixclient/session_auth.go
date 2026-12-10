package matrixclient

import (
	"context"
	"errors"
	"net/http"
	"time"

	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/session"
)

type SessionResolver interface {
	Resolve(context.Context, *http.Request) app.SessionResolution
	ApplyRenewal(http.ResponseWriter, app.SessionRenewal)
}

type SessionDevices interface {
	Admit(context.Context, app.SessionResolution, uuid.UUID) (uuid.UUID, error)
	Release(context.Context, app.SessionResolution, uuid.UUID) error
}

type SessionAuth struct {
	Resolver   SessionResolver
	Devices    SessionDevices
	Logger     *zap.Logger
	CookieName string
}

func (a *SessionAuth) serveResolved(ctx context.Context, w http.ResponseWriter, r *http.Request, next http.Handler, resolved app.SessionResolution, instance uuid.UUID, peek bool) {
	if resolved.State == app.SessionAbsent && peek && len(r.CookiesNamed(a.CookieName)) == 0 {
		ctx := app.WithActor(ctx, app.ActorContext{Anonymous: true})
		ctx = WithSession(ctx, Session{ActorID: app.ActorFrom(ctx).Effective})
		next.ServeHTTP(w, r.WithContext(ctx))
		return
	}
	ctx, sess, err := a.authenticate(ctx, resolved, instance)
	if err != nil {
		WriteError(w, err)
		return
	}
	if resolved.Renewal != nil {
		a.Resolver.ApplyRenewal(w, *resolved.Renewal)
	}
	ctx = WithSession(app.WithSessionResolution(ctx, resolved), sess)
	next.ServeHTTP(w, r.WithContext(ctx))
}

func (a *SessionAuth) authenticate(ctx context.Context, resolved app.SessionResolution, instance uuid.UUID) (context.Context, Session, error) {
	ctx, err := a.resolvedContext(ctx, resolved)
	if err != nil {
		return nil, Session{}, err
	}
	device, err := a.Devices.Admit(ctx, resolved, instance)
	if err != nil {
		return nil, Session{}, a.admissionError(ctx, err)
	}
	sess := Session{ActorID: resolved.Actor.Effective, DeviceID: device.String(), Authority: app.MessageAuthorityPlatformSession}
	ctx = app.WithMessageIdentity(ctx, app.MessageIdentity{
		Transport: app.MessageTransportMatrix, Authority: sess.Authority, DeviceID: sess.DeviceID,
	})
	return ctx, sess, nil
}

func (a *SessionAuth) resolvedContext(ctx context.Context, resolved app.SessionResolution) (context.Context, error) {
	switch resolved.State {
	case app.SessionAbsent, app.SessionInvalid, app.SessionSecondFactorRequired:
		return nil, UnknownToken(false)
	case app.SessionUnavailable:
		return nil, a.unavailable(ctx, "session resolution", resolved.Err)
	case app.SessionValid:
	default:
		return nil, a.invariant(ctx, "unknown session resolution")
	}
	actor := resolved.Actor
	if !time.Now().Before(resolved.ExpiresAt) {
		return nil, UnknownToken(false)
	}
	return app.WithActor(ctx, actor), nil
}

func (a *SessionAuth) admissionError(ctx context.Context, err error) error {
	var terminated *session.TerminatedError
	switch {
	case errors.Is(err, domain.ErrNotFound), errors.As(err, &terminated):
		return UnknownToken(false)
	case errors.Is(err, app.ErrMatrixClientInstanceLimit):
		return &Error{Status: http.StatusForbidden, Code: "io.alkemio.client_instance_limit", Message: "too many active chat tabs"}
	case errors.Is(err, domain.ErrKindUnbound), errors.Is(err, domain.ErrInvalid):
		return a.invariant(ctx, "session device declaration refused")
	default:
		return a.unavailable(ctx, "device admission", err)
	}
}

func (a *SessionAuth) invariant(ctx context.Context, reason string) error {
	a.Logger.Error("platform Matrix session invariant refused", zap.String("reason", reason), zap.String("requestID", chimiddleware.GetReqID(ctx)))
	return &Error{Status: http.StatusInternalServerError, Code: "M_UNKNOWN", Message: "internal error"}
}

// unavailable answers a platform session step that did not complete. A request whose client already left answers 499
// and logs nothing: nobody reads the answer, and a store that saw only the cancellation did not fail.
func (a *SessionAuth) unavailable(ctx context.Context, stage string, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return &Error{Status: middleware.StatusClientClosedRequest, Code: "M_UNKNOWN", Message: "client closed request"}
	}
	a.Logger.Warn("platform Matrix session unavailable", zap.String("stage", stage), logging.ErrorDetails(err),
		zap.String("requestID", chimiddleware.GetReqID(ctx)))
	return Unavailable(5 * time.Second)
}
