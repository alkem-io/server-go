package matrixclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/alkem-io/server-go/internal/app"
)

const GatewayIdentityHeader = "X-Alkemio-Matrix-Identity"

type gatewayIdentity struct {
	Device app.MessageIdentity `json:"device"`
	// Stream is what a sync stream's recheck needs, forwarded on the stream route only (#22).
	Stream *gatewayStream `json:"stream,omitempty"`
}

type gatewayStream struct {
	Session string `json:"session,omitempty"` // the platform session's opaque handle
	Until   int64  `json:"until,omitempty"`   // when the credential must be renewed, in Unix seconds
}

type Gateway struct {
	platform *SessionAuth
	bearer   *Auth
	origin   string
	host     string // the platform's address, origin without its scheme
	hubs     HubOrigins
}

// HubOrigins recognises a registered innovation hub's own address, where the web client opens its chat in place (#327).
type HubOrigins interface {
	IsHubOrigin(ctx context.Context, origin string) (bool, error)
}

// originAdmitted marks a request whose address and origin Boundary has admitted, so each request reads the hubs once.
type originAdmitted struct{}

// Boundary admits the web client's session requests by allowSite's one rule, same-origin only, so they carry no CORS
// grant; every other request takes the bearer path.
func (g *Gateway) Boundary(next http.Handler) http.Handler {
	stock := BearerBoundary()(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested := strings.ToLower(r.Header.Get("Access-Control-Request-Headers"))
		if r.Header.Get("X-Alkemio-Client") == "web" || strings.Contains(requested, "x-alkemio-client") {
			switch {
			case r.Header.Get(GatewayIdentityHeader) != "":
				// Forward-auth decided the address and origin when it issued this identity; the edge clears a client's own.
				next.ServeHTTP(w, r)
			case g.allowSite(w, r):
				// Decided once: the admission below reads the verdict instead of reading the hubs again.
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), originAdmitted{}, true)))
			}
			return
		}
		stock.ServeHTTP(w, r)
	})
}

func NewGateway(platform *SessionAuth, bearer *Auth, platformURL string, hubs HubOrigins) (*Gateway, error) {
	origin, err := sessionPlatformOrigin(platformURL)
	if err != nil {
		return nil, err
	}
	_, host, _ := strings.Cut(origin, "://")
	return &Gateway{platform: platform, bearer: bearer, origin: origin, host: strings.ToLower(host), hubs: hubs}, nil
}

// Admit runs on the ForwardAuth listener, before either Core or File sees the request.
func (g *Gateway) Admit(next http.Handler, allowAnonymous bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.admit(w, r, next, allowAnonymous)
	})
}

func (g *Gateway) admit(w http.ResponseWriter, r *http.Request, next http.Handler, allowAnonymous bool) {
	ctx := r.Context()
	resolved := g.platform.Resolver.Resolve(ctx, r)
	switch resolved.State {
	case app.SessionValid:
		g.platformEntry(w, r, next, resolved, false)
	case app.SessionUnavailable:
		WriteError(w, g.platform.unavailable(ctx, "session resolution", resolved.Err))
	case app.SessionSecondFactorRequired:
		WriteError(w, UnknownToken(false))
	case app.SessionAbsent, app.SessionInvalid:
		token, err := accessToken(r)
		var matrixErr *Error
		if err == nil {
			ctx, err = g.bearer.authenticate(ctx, token)
			if err == nil {
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		} else if errors.As(err, &matrixErr) && matrixErr.Code == "M_MISSING_TOKEN" && r.Header.Get("X-Alkemio-Client") == "web" {
			g.platformEntry(w, r, next, resolved, allowAnonymous)
			return
		}
		WriteError(w, err)
	default:
		WriteError(w, g.platform.invariant(ctx, "unknown session resolution"))
	}
}

func (g *Gateway) platformEntry(w http.ResponseWriter, r *http.Request, next http.Handler, resolved app.SessionResolution, peek bool) {
	if r.Context().Value(originAdmitted{}) == nil && !g.allowSite(w, r) {
		return
	}
	webClientBoundary(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.platform.serveResolved(r.Context(), w, r, next, resolved, peek)
	})).ServeHTTP(w, r)
}

// allowSite admits a browser request only on its own address, the platform's or a registered hub's (#327): an Origin,
// when present, is exactly that address's origin, so every admitted request is same-origin. The edge names the address
// the browser used in X-Forwarded-Host; any other address is refused, with or without an Origin. The hubs are read at
// most once.
func (g *Gateway) allowSite(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Add("Vary", "Origin")
	host := strings.ToLower(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = strings.ToLower(r.Host)
	}
	own := "https://" + host
	if host == g.host {
		own = g.origin // the configured scheme, plain HTTP on a local stack
	}
	origins := r.Header.Values("Origin")
	ok := len(origins) == 0 || len(origins) == 1 && origins[0] == own
	if ok && own != g.origin {
		var err error
		if ok, err = g.hubs.IsHubOrigin(r.Context(), own); err != nil {
			WriteError(w, g.platform.unavailable(r.Context(), "hub origin", err))
			return false
		}
	}
	if !ok {
		WriteError(w, Forbidden("same-origin request on the platform or a registered hub required"))
	}
	return ok
}

func WriteGatewayIdentity(w http.ResponseWriter, r *http.Request) error {
	if identity, ok := app.MessageIdentityFrom(r.Context()); ok {
		forwarded := gatewayIdentity{Device: identity}
		if u, err := url.ParseRequestURI(r.Header.Get("X-Forwarded-Uri")); err == nil && u.Path == "/_matrix/client"+syncStreamPath {
			forwarded.Stream = streamIdentity(r.Context())
		}
		encoded, err := json.Marshal(forwarded)
		if err != nil {
			return err
		}
		w.Header().Set(GatewayIdentityHeader, base64.RawURLEncoding.EncodeToString(encoded))
	}
	return nil
}

// streamIdentity is what a stream's recheck needs: the platform session's handle and when its idle renewal falls due,
// or the bearer's expiry.
func streamIdentity(ctx context.Context) *gatewayStream {
	if session, ok := app.SessionResolutionFrom(ctx); ok {
		return &gatewayStream{Session: session.SessionID, Until: session.RenewAt.Unix()}
	}
	principal, _ := ctx.Value(principalKey{}).(app.MatrixPrincipal)
	return &gatewayStream{Until: principal.ExpiresAt}
}

// Readmit repeats a sync stream's admission before each of its steps (#22), as Admit ran it when the stream opened: the
// platform session again by its forwarded handle, without renewal, or the bearer again with its actor and live device
// grant. It answers when the credential must be renewed; a refusal is a streamSignedOut naming its reason.
func (g *Gateway) Readmit(ctx context.Context, r *http.Request, sess Session) (time.Time, error) {
	if sess.Authority != app.MessageAuthorityPlatformSession {
		return g.bearer.readmit(ctx, r, sess)
	}
	credential, _ := ctx.Value(streamCredentialKey{}).(streamCredential)
	resolved := g.platform.Resolver.Recheck(ctx, credential.handle)
	switch {
	case resolved.State == app.SessionUnavailable:
		return time.Time{}, g.platform.unavailable(ctx, "stream session recheck", resolved.Err)
	case resolved.State != app.SessionValid || resolved.Actor.Effective != sess.ActorID:
		return time.Time{}, streamSignedOut{"logout"}
	}
	return resolved.RenewAt, nil
}

// Forwarded binds the trusted device assertion on the private Core listener.
func (g *Gateway) Forwarded(next http.Handler, peek bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveForwarded(w, r, next, peek)
	})
}

func serveForwarded(w http.ResponseWriter, r *http.Request, next http.Handler, peek bool) {
	ctx := r.Context()
	actor := app.ActorFrom(ctx)
	if actor.Anonymous && peek {
		next.ServeHTTP(w, r.WithContext(WithSession(ctx, Session{ActorID: actor.Effective})))
		return
	}
	ctx, err := forwardedSession(ctx, r, actor)
	if err != nil {
		WriteError(w, err)
		return
	}
	next.ServeHTTP(w, r.WithContext(ctx))
}

func forwardedSession(ctx context.Context, r *http.Request, actor app.ActorContext) (context.Context, error) {
	var forwarded gatewayIdentity
	values := r.Header.Values(GatewayIdentityHeader)
	if actor.Anonymous || !actor.Authentication.Authenticated || len(values) != 1 {
		return nil, MissingToken()
	}
	raw, err := base64.RawURLEncoding.DecodeString(values[0])
	if err != nil || json.Unmarshal(raw, &forwarded) != nil || forwarded.Device.Transport != app.MessageTransportMatrix {
		return nil, UnknownToken(false)
	}
	identity := forwarded.Device
	ctx = app.WithMessageIdentity(ctx, identity)
	if stream := forwarded.Stream; stream != nil {
		credential := streamCredential{handle: stream.Session}
		if stream.Until != 0 {
			credential.until = time.Unix(stream.Until, 0)
		}
		ctx = context.WithValue(ctx, streamCredentialKey{}, credential)
	}
	if _, ok := app.MessageIdentityFrom(ctx); !ok {
		return nil, UnknownToken(false)
	}
	sess := Session{ActorID: actor.Effective, DeviceID: identity.DeviceID, Authority: identity.Authority}
	_, hasPlatformSession := app.SessionResolutionFrom(ctx)
	switch identity.Authority {
	case app.MessageAuthorityPlatformSession:
		if !hasPlatformSession {
			return nil, UnknownToken(false)
		}
	case app.MessageAuthorityBearer:
		if hasPlatformSession {
			return nil, UnknownToken(false)
		}
		ctx = context.WithValue(ctx, bearerRequestKey{}, r)
		ctx = context.WithValue(ctx, principalKey{}, app.MatrixPrincipal{
			RequesterID: actor.Requester, EffectiveID: actor.Effective, Subject: actor.KratosID, DeviceID: identity.DeviceID,
			ClientID: identity.GrantRef.ClientID, ConsentRequestID: identity.GrantRef.ConsentRequestID,
		})
	default:
		return nil, UnknownToken(false)
	}
	return WithSession(ctx, sess), nil
}
