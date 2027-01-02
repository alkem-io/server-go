package matrixclient

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

type MatrixAuthenticator interface {
	Authenticate(context.Context, string) (*app.MatrixPrincipal, error)
}

var _ MatrixAuthenticator = (*app.OIDCProvider)(nil)

type Auth struct {
	Provider MatrixAuthenticator
	Grants   app.DeviceGrants
	Resolve  func(context.Context, uuid.UUID, uuid.UUID) (app.ActorContext, error)
	Logger   *zap.Logger
}

type principalKey struct{}
type bearerRequestKey struct{}

const authRetryAfter = time.Second

func verifiedWriteContext(ctx context.Context) (context.Context, Session, error) {
	s, ok := SessionFrom(ctx)
	actor := app.ActorFrom(ctx)
	identity, bound := app.MessageIdentityFrom(ctx)
	if !ok || actor.Anonymous || actor.Requester == uuid.Nil || actor.Effective != s.ActorID || s.ActorID == uuid.Nil || s.DeviceID == "" ||
		!bound || identity.Transport != app.MessageTransportMatrix || identity.DeviceID != s.DeviceID || identity.Authority != s.Authority {
		return nil, Session{}, UnknownToken(false)
	}
	return ctx, s, nil
}

func accessToken(r *http.Request) (string, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", UnknownToken(false)
	}
	values, hasQuery := query["access_token"]
	headers := r.Header.Values("Authorization")
	if len(headers) == 0 && !hasQuery {
		return "", MissingToken()
	}
	var token string
	if len(headers) > 0 {
		parts := strings.Fields(headers[0])
		if len(headers) != 1 || len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			return "", UnknownToken(false)
		}
		token = parts[1]
	}
	if hasQuery {
		if len(values) != 1 || values[0] == "" || strings.ContainsAny(values[0], " \t\r\n") || (token != "" && token != values[0]) {
			return "", UnknownToken(false)
		}
		token = values[0]
	}
	return token, nil
}

func (a *Auth) authenticate(ctx context.Context, token string) (context.Context, error) {
	p, err := a.Provider.Authenticate(ctx, token)
	if err != nil {
		return nil, a.providerError(ctx, err)
	}
	ctx, err = a.actorContext(ctx, p)
	if err != nil {
		return nil, err
	}
	ctx = WithSession(ctx, Session{ActorID: p.EffectiveID, DeviceID: p.DeviceID, Authority: app.MessageAuthorityBearer})
	ctx = context.WithValue(ctx, principalKey{}, *p)
	ref := app.DeviceGrantRef{ClientID: p.ClientID, ConsentRequestID: p.ConsentRequestID}
	ctx = app.WithMessageIdentity(ctx, app.MessageIdentity{DeviceID: p.DeviceID, Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityBearer, GrantRef: &ref})
	if err := a.requireLiveGrant(ctx, *p); err != nil {
		return nil, err
	}
	return ctx, nil
}

func (a *Auth) actorContext(ctx context.Context, p *app.MatrixPrincipal) (context.Context, error) {
	if p == nil || p.RequesterID == uuid.Nil || p.EffectiveID == uuid.Nil || p.DeviceID == "" || p.ClientID == "" || p.Subject == uuid.Nil || p.ConsentRequestID == uuid.Nil {
		return nil, a.unavailable(ctx, "matrix provider returned incomplete identity")
	}
	var proof app.SessionInfo
	if p.AuthenticatedAt > 0 {
		signedIn := time.Unix(p.AuthenticatedAt, 0).UTC()
		proof.AuthenticatedAt, proof.SignedInAt = &signedIn, &signedIn
	}
	ctx = app.WithActor(ctx, app.ActorContext{Requester: p.RequesterID, Effective: p.EffectiveID, KratosID: p.Subject, Authentication: proof})
	actor, err := a.Resolve(ctx, p.EffectiveID, p.Subject)
	if errors.Is(err, app.ErrUnauthenticated) {
		return nil, UnknownToken(false)
	}
	if err != nil || actor.Anonymous || actor.Requester != p.EffectiveID || actor.Effective != p.EffectiveID || actor.KratosID != p.Subject {
		return nil, a.unavailable(ctx, "matrix actor resolution failed")
	}
	actor.Requester = p.RequesterID
	actor.Authentication = app.SessionInfo{Authenticated: true, AuthMethods: []string{"bearer"}}
	return app.WithActor(ctx, actor), nil
}

// Logout ends the same provider grant admitted by ForwardAuth. Classic calls
// this endpoint for its current device instead of using the issuer's revocation URL.
func (a *Auth) Logout(w http.ResponseWriter, r *http.Request) {
	ctx, s, err := verifiedWriteContext(r.Context())
	if err != nil || s.Authority != app.MessageAuthorityBearer {
		WriteError(w, UnknownToken(false))
		return
	}
	p, verified := ctx.Value(principalKey{}).(app.MatrixPrincipal)
	request, bound := ctx.Value(bearerRequestKey{}).(*http.Request)
	revoker, supported := a.Provider.(interface {
		RevokeDeviceGrant(context.Context, app.DeviceGrant, string) (bool, error)
	})
	if !verified || !bound || !supported {
		WriteError(w, a.unavailable(ctx, "matrix logout authority unavailable"))
		return
	}
	token, err := accessToken(request)
	if err != nil {
		WriteError(w, err)
		return
	}
	grant := app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: p.ClientID, ConsentRequestID: p.ConsentRequestID},
		RequesterID: p.RequesterID, EffectiveID: p.EffectiveID, Subject: p.Subject, DeviceID: p.DeviceID, State: app.DeviceGrantLive}
	revoked, err := revoker.RevokeDeviceGrant(ctx, grant, token)
	if err != nil || !revoked {
		WriteError(w, a.unavailable(ctx, "matrix logout not confirmed"))
		return
	}
	WriteJSON(w, http.StatusOK, struct{}{})
}

// readmit verifies a stream's bearer again as authenticate does, naming the check that refused it (#22).
func (a *Auth) readmit(ctx context.Context, r *http.Request, sess Session) (time.Time, error) {
	token, err := accessToken(r)
	if err != nil {
		return time.Time{}, streamSignedOut{"logout"}
	}
	p, err := a.Provider.Authenticate(ctx, token)
	switch {
	case errors.Is(err, app.ErrUnauthenticated):
		return time.Time{}, streamSignedOut{"logout"}
	case err != nil:
		return time.Time{}, a.providerError(ctx, err)
	case p.EffectiveID != sess.ActorID || p.DeviceID != sess.DeviceID:
		return time.Time{}, streamSignedOut{"logout"}
	}
	if _, err := a.actorContext(ctx, p); err != nil {
		return time.Time{}, refusedAs(err, "parked")
	}
	if err := a.requireLiveGrant(ctx, *p); err != nil {
		return time.Time{}, refusedAs(err, "revoked")
	}
	if p.ExpiresAt == 0 {
		return time.Time{}, nil
	}
	return time.Unix(p.ExpiresAt, 0), nil
}

// refusedAs is a refused admission step as a stream's sign-out reason; a step that did not complete stays an error.
func refusedAs(err error, reason string) error {
	var refused *Error
	if errors.As(err, &refused) && refused.Code == "M_UNKNOWN_TOKEN" {
		return streamSignedOut{reason}
	}
	return err
}

func (a *Auth) requireLiveGrant(ctx context.Context, p app.MatrixPrincipal) error {
	identity, _ := app.MessageIdentityFrom(ctx)
	ref := app.DeviceGrantRef{ClientID: p.ClientID, ConsentRequestID: p.ConsentRequestID}
	if identity.GrantRef == nil || *identity.GrantRef != ref {
		return UnknownToken(false)
	}
	grant, err := a.Grants.DeviceGrant(ctx, p.EffectiveID, p.DeviceID)
	if errors.Is(err, domain.ErrNotFound) || invalidDeviceBinding(err) {
		return UnknownToken(false)
	}
	if err != nil {
		return a.unavailable(ctx, "matrix device binding unavailable")
	}
	if grant == nil || grant.State != app.DeviceGrantLive || grant.DeviceGrantRef != ref ||
		grant.EffectiveID != p.EffectiveID || grant.RequesterID != p.RequesterID ||
		grant.Subject != p.Subject || grant.DeviceID != p.DeviceID {
		return UnknownToken(false)
	}
	return nil
}

func (a *Auth) providerError(ctx context.Context, err error) error {
	if errors.Is(err, app.ErrUnauthenticated) {
		return UnknownToken(false)
	}
	return a.unavailable(ctx, "matrix identity provider unavailable")
}

func (a *Auth) unavailable(ctx context.Context, message string) error {
	actor := app.ActorFrom(ctx)
	logging.LoggerOr(ctx, a.Logger).Error(message, zap.Stringer("actorId", actor.Effective))
	return Unavailable(authRetryAfter)
}
