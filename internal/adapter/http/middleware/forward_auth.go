package middleware

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

const ForwardedActorHeader = "X-Alkemio-Request-Context"
const ForwardedActorIDHeader = "X-Alkemio-Actor-Id"

type forwardAuthContext struct {
	Requester      uuid.UUID             `json:"requester"`
	Effective      uuid.UUID             `json:"effective"`
	Anonymous      bool                  `json:"anonymous"`
	KratosID       uuid.UUID             `json:"kratosId"`
	Authentication app.SessionInfo       `json:"session"`
	VerifiedEmail  string                `json:"verifiedEmail,omitempty"`
	CookieSession  *forwardCookieSession `json:"cookieSession,omitempty"`
}

type forwardCookieSession struct {
	ExpiresAt         time.Time `json:"expiresAt"`
	AbsoluteExpiresAt time.Time `json:"absoluteExpiresAt"`
}

func ForwardAuth(cfg AuthConfig, logger *zap.Logger) http.Handler {
	return forwardAuth(cfg, logger, func(w http.ResponseWriter, r *http.Request) {
		WriteForwardedActor(w, r, logger)
	})
}

// WriteForwardedActor writes the private gateway assertion for an already admitted request.
func WriteForwardedActor(w http.ResponseWriter, r *http.Request, logger *zap.Logger) {
	actor := app.ActorFrom(r.Context())
	identity := forwardAuthContext{
		Requester: actor.Requester, Effective: actor.Effective, Anonymous: actor.Anonymous,
		KratosID: actor.KratosID, Authentication: actor.Authentication, VerifiedEmail: actor.VerifiedEmail,
	}
	if session, ok := app.SessionResolutionFrom(r.Context()); ok {
		identity.CookieSession = &forwardCookieSession{ExpiresAt: session.ExpiresAt, AbsoluteExpiresAt: session.AbsoluteExpiresAt}
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		logger.Error("encode gateway actor context", zap.Error(err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set(ForwardedActorHeader, base64.RawURLEncoding.EncodeToString(encoded))
	w.WriteHeader(http.StatusNoContent)
}

func ForwardAuthActor(cfg AuthConfig, logger *zap.Logger) http.Handler {
	return forwardAuth(cfg, logger, func(w http.ResponseWriter, r *http.Request) {
		actor := app.ActorFrom(r.Context())
		actorID := actor.Effective
		if actor.Anonymous {
			actorID = uuid.Nil
		}
		w.Header().Set(ForwardedActorIDHeader, actorID.String())
		w.WriteHeader(http.StatusOK)
	})
}

func forwardAuth(cfg AuthConfig, logger *zap.Logger, next http.HandlerFunc) http.Handler {
	admit := Auth(cfg, logger, next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		admit.ServeHTTP(w, r)
	})
}

// ForwardedActor is mounted only on Core's private listener.
func ForwardedActor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values := r.Header.Values(ForwardedActorHeader)
		if len(values) != 1 {
			writeUnauthenticated(w)
			return
		}
		raw, err := base64.RawURLEncoding.DecodeString(values[0])
		if err != nil {
			writeUnauthenticated(w)
			return
		}
		var identity forwardAuthContext
		if err := json.Unmarshal(raw, &identity); err != nil || !identity.valid() {
			writeUnauthenticated(w)
			return
		}
		actor := app.ActorContext{
			Requester: identity.Requester, Effective: identity.Effective, Anonymous: identity.Anonymous,
			KratosID: identity.KratosID, Authentication: identity.Authentication, VerifiedEmail: identity.VerifiedEmail,
		}
		if session := identity.CookieSession; session != nil {
			if session.ExpiresAt.IsZero() || session.AbsoluteExpiresAt.IsZero() || session.ExpiresAt.After(session.AbsoluteExpiresAt) {
				writeUnauthenticated(w)
				return
			}
			resolved := app.SessionResolution{
				State: app.SessionValid, Actor: actor, ExpiresAt: session.ExpiresAt, AbsoluteExpiresAt: session.AbsoluteExpiresAt,
			}
			next.ServeHTTP(w, r.WithContext(app.WithSessionResolution(app.WithActor(r.Context(), actor), resolved)))
			return
		}
		next.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), actor)))
	})
}

func (identity forwardAuthContext) valid() bool {
	if identity.Anonymous {
		return identity.Requester == entity.AnonymousActorID && identity.Effective == entity.AnonymousActorID &&
			!identity.Authentication.Authenticated && !identity.Authentication.Fresh &&
			identity.Authentication.IssuedAt == nil && len(identity.Authentication.AuthMethods) == 0 &&
			identity.KratosID == uuid.Nil && identity.VerifiedEmail == "" && identity.CookieSession == nil
	}
	return identity.Authentication.Authenticated && identity.Requester != uuid.Nil && identity.Effective != uuid.Nil &&
		identity.Requester != entity.AnonymousActorID && identity.Effective != entity.AnonymousActorID
}
