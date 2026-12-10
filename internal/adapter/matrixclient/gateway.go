package matrixclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/cors"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

const GatewayIdentityHeader = "X-Alkemio-Matrix-Identity"

type gatewayIdentity struct {
	Device app.MessageIdentity `json:"device"`
}

type Gateway struct {
	platform *SessionAuth
	bearer   *Auth
	origin   string
}

func (g *Gateway) Boundary(next http.Handler) http.Handler {
	web := cors.Handler(cors.Options{
		AllowedOrigins:   []string{g.origin},
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		ExposedHeaders:   []string{logging.RequestHeader, logging.ErrorHeader},
		AllowedHeaders:   []string{"Accept", "Content-Type", "X-Request-Id", "X-Alkemio-Client", "X-Alkemio-Client-Instance"},
		AllowCredentials: true,
	})(next)
	stock := BearerBoundary()(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested := strings.ToLower(r.Header.Get("Access-Control-Request-Headers"))
		if r.Header.Get("X-Alkemio-Client") == "web" || strings.Contains(requested, "x-alkemio-client") {
			if g.allowPlatformOrigin(w, r) {
				web.ServeHTTP(w, r)
			}
			return
		}
		stock.ServeHTTP(w, r)
	})
}

func NewGateway(platform *SessionAuth, bearer *Auth, platformURL string) (*Gateway, error) {
	origin, err := sessionPlatformOrigin(platformURL)
	if err != nil {
		return nil, err
	}
	return &Gateway{platform: platform, bearer: bearer, origin: origin}, nil
}

// Admit runs on the ForwardAuth listener, before either Core or File sees the request.
func (g *Gateway) Admit(next http.Handler, allowAnonymous bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.admit(w, r, next, allowAnonymous)
	})
}

func (g *Gateway) ReleaseInstance(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !g.allowPlatformOrigin(w, r) {
		return
	}
	resolved := g.platform.Resolver.Resolve(r.Context(), r)
	if resolved.State != app.SessionAbsent && resolved.State != app.SessionInvalid {
		ctx, err := g.platform.resolvedContext(r.Context(), resolved)
		if err != nil {
			WriteError(w, err)
			return
		}
		instance, _ := ClientInstanceFrom(ctx)
		if err := g.platform.Devices.Release(ctx, resolved, instance); err != nil {
			WriteError(w, g.platform.admissionError(ctx, err))
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) admit(w http.ResponseWriter, r *http.Request, next http.Handler, allowAnonymous bool) {
	ctx := r.Context()
	resolved := g.platform.Resolver.Resolve(ctx, r)
	switch resolved.State {
	case app.SessionValid:
		g.platformEntry(w, r, next, resolved, false)
	case app.SessionUnavailable:
		if errors.Is(ctx.Err(), context.Canceled) {
			w.WriteHeader(middleware.StatusClientClosedRequest)
			return
		}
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
	if !g.allowPlatformOrigin(w, r) {
		return
	}
	SessionInstanceBoundary(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		instance, _ := ClientInstanceFrom(r.Context())
		g.platform.serveResolved(r.Context(), w, r, next, resolved, instance, peek)
	})).ServeHTTP(w, r)
}

func (g *Gateway) allowPlatformOrigin(w http.ResponseWriter, r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) > 1 || (len(origins) == 1 && origins[0] != g.origin) {
		w.Header().Add("Vary", "Origin")
		WriteError(w, Forbidden("platform origin required"))
		return false
	}
	return true
}

func WriteGatewayIdentity(w http.ResponseWriter, r *http.Request) error {
	if identity, ok := app.MessageIdentityFrom(r.Context()); ok {
		encoded, err := json.Marshal(gatewayIdentity{Device: identity})
		if err != nil {
			return err
		}
		w.Header().Set(GatewayIdentityHeader, base64.RawURLEncoding.EncodeToString(encoded))
	}
	return nil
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
