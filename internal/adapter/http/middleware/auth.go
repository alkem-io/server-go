package middleware

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/devtoken"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/session"
)

const (
	claimActorID = "alkemio_actor_id"
	claimMarker  = "non_interactive_login"
)

// SessionConfig is the cookie-strategy half of the chain; shared with the
// BFF handlers (they set/clear the same cookie and read the same store).
type SessionConfig struct {
	Store                   session.Store
	CookieName              string
	CookieDomain            string
	CookieSecure            bool
	Key                     []byte // decoded SESSION_SIGNING_KEY
	PrivilegedSessionMaxAge time.Duration
	IdleTTL                 time.Duration
	AbsoluteTTL             time.Duration
	GuestIdleTTL            time.Duration
	GuestAbsoluteTTL        time.Duration
}

// BearerVerifier validates an RS256 Hydra bearer token (the JWKS
// implementation plugs into this slot). Returns the actor id and the token subject
// (= Kratos identity id).
type BearerVerifier interface {
	Verify(ctx context.Context, raw string) (BearerIdentity, error)
}

// ResolveActor admits the actor and builds the request's actor context.
type ResolveActor func(ctx context.Context, actorID, kratosID uuid.UUID) (app.ActorContext, error)

// AuthConfig assembles the chain: cookie session → Hydra bearer →
// dev HS256 → anonymous. Nil strategy fields disable that strategy.
type AuthConfig struct {
	BFFClientID app.OAuthClientID
	Session     *SessionConfig
	Bearer      BearerVerifier
	Dev         config.NonInteractive
	Resolve     ResolveActor
}

// Auth admits anonymous requests only when credentials are absent.
func Auth(cfg AuthConfig, logger *zap.Logger, next http.Handler) http.Handler {
	devKey := devtoken.DecodeKey(cfg.Dev.SigningKey)
	sessions := NewSessionResolver(cfg)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resolved := sessions.Resolve(r.Context(), r)
		switch resolved.State {
		case app.SessionValid:
			if resolved.Renewal != nil {
				sessions.ApplyRenewal(w, *resolved.Renewal)
			}
			next.ServeHTTP(w, r.WithContext(app.WithSessionResolution(app.WithActor(r.Context(), resolved.Actor), resolved)))
			return
		case app.SessionUnavailable:
			writeSessionFailure(w, r, logger, "session store unavailable", resolved.Err)
			return
		case app.SessionSecondFactorRequired:
			writeAdmissionError(w, http.StatusForbidden, "SECOND_FACTOR_REQUIRED", app.ErrSecondFactorRequired.Error())
			return
		case app.SessionInvalid:
			http.SetCookie(w, cfg.Session.ClearSessionCookie())
			writeUnauthenticated(w)
			return
		}
		if headers := r.Header.Values("Authorization"); len(headers) > 0 {
			fields := strings.Fields(headers[0])
			if len(headers) != 1 || len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
				writeUnauthenticated(w)
				return
			}
			actor, err := cfg.bearerActor(r.Context(), fields[1], devKey)
			if err != nil {
				switch {
				case errors.Is(err, app.ErrUnauthenticated):
					writeUnauthenticated(w)
				case errors.Is(err, app.ErrSecondFactorRequired):
					writeAdmissionError(w, http.StatusForbidden, "SECOND_FACTOR_REQUIRED", app.ErrSecondFactorRequired.Error())
				default:
					writeSessionFailure(w, r, logger, "authentication unavailable", err)
				}
				return
			}
			next.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), actor)))
			return
		}
		next.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), app.ActorContext{Requester: entity.AnonymousActorID, Effective: entity.AnonymousActorID, Anonymous: true})))
	})
}

func (cfg AuthConfig) bearerActor(ctx context.Context, raw string, devKey []byte) (app.ActorContext, error) {
	identity, err := BearerIdentity{}, app.ErrUnauthenticated
	if cfg.Bearer != nil {
		identity, err = cfg.Bearer.Verify(ctx, raw)
		if errors.Is(err, domain.ErrUnavailable) {
			return app.ActorContext{}, err
		}
	}
	if err != nil && cfg.Dev.Enabled {
		identity, err = verifyNonInteractive(raw, devKey)
	}
	if err != nil {
		return app.ActorContext{}, app.ErrUnauthenticated
	}
	authentication := app.SessionInfo{Authenticated: true, IssuedAt: identity.IssuedAt, AuthenticatedAt: identity.AuthenticatedAt, AAL2: identity.AAL2}
	if identity.ClientID == cfg.BFFClientID {
		// An older platform token without original proof predates a reset.
		authentication.FirstPartyAuthAt = cmp.Or(identity.AuthenticatedAt, new(time.Time))
	}
	actor, err := cfg.resolve(ctx, identity.ActorID, identity.KratosID, authentication)
	if err != nil {
		return app.ActorContext{}, err
	}
	authentication.AuthMethods = []string{"bearer"}
	actor.Authentication = authentication
	actor.VerifiedEmail = identity.VerifiedEmail
	return actor, nil
}

func (cfg AuthConfig) resolve(ctx context.Context, actorID, kratosID uuid.UUID, authentication app.SessionInfo) (app.ActorContext, error) {
	ctx = app.WithActor(ctx, app.ActorContext{Requester: actorID, Effective: actorID, KratosID: kratosID,
		Authentication: authentication})
	if cfg.Resolve == nil {
		return app.ActorContext{}, fmt.Errorf("actor admission is not configured: %w", domain.ErrUnavailable)
	}
	return cfg.Resolve(ctx, actorID, kratosID)
}

func verifyNonInteractive(raw string, key []byte) (BearerIdentity, error) {
	claims := jwt.MapClaims{}
	_, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return key, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(devtoken.Issuer),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return BearerIdentity{}, err
	}
	if marker, _ := claims[claimMarker].(bool); !marker {
		return BearerIdentity{}, jwt.ErrTokenInvalidClaims
	}
	actorStr, _ := claims[claimActorID].(string)
	id, err := uuid.Parse(actorStr)
	if err != nil {
		return BearerIdentity{}, jwt.ErrTokenInvalidClaims
	}
	iat, err := claims.GetIssuedAt()
	if err != nil {
		return BearerIdentity{}, err
	}
	identity := BearerIdentity{ActorID: id}
	subject, err := claims.GetSubject()
	if err != nil {
		return BearerIdentity{}, err
	}
	if subject != "" && subject != id.String() {
		identity.KratosID, err = uuid.Parse(subject)
		if err != nil || identity.KratosID == uuid.Nil {
			return BearerIdentity{}, jwt.ErrTokenInvalidClaims
		}
	}
	if iat != nil {
		issued := iat.Time
		identity.IssuedAt = &issued
	}
	return identity, nil
}
