// Package session defines the Redis-backed BFF session port.
// Interface + record only — the implementation lives in adapter/redis.
// The session record is the ONLY place tokens exist outside Hydra.
package session

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Session mirrors the upstream record shape; JSON field
// names are the upstream snake_case ones. All times are epoch seconds.
type Session struct {
	Sub          uuid.UUID `json:"sub"`
	ActorID      uuid.UUID `json:"alkemio_actor_id"`
	AccessToken  string    `json:"access_token"`
	IDToken      string    `json:"id_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    int64     `json:"expires_at"`
	// ValidUntil is the session store's actual expiry, independent of the OIDC token expiry.
	ValidUntil        time.Time `json:"-"`
	AbsoluteExpiresAt int64     `json:"absolute_expires_at"`
	VerifiedEmail     string    `json:"verified_email"`
	AMR               []string  `json:"amr"`
	CreatedAt         int64     `json:"created_at"`
	AuthenticatedAt   int64     `json:"alkemio_authenticated_at,omitempty"`
	AAL2              bool      `json:"aal2,omitempty"`
	SecondFactorWays  *int      `json:"second_factor_ways,omitempty"`
	LastRefreshedAt   int64     `json:"last_refreshed_at,omitempty"`
	LastExtendedAt    int64     `json:"last_extended_at,omitempty"`
	ClientID          string    `json:"client_id"`
}

func (s *Session) LiveAt(now time.Time) bool {
	return s != nil && s.ActorID != uuid.Nil && now.Unix() < s.AbsoluteExpiresAt && now.Before(s.ValidUntil)
}

// TerminatedError is returned by Get when the sid resolves to a tombstone:
// the session was explicitly torn down (logout, refresh failure) — the caller
// treats it as unauthenticated and clears the cookie, never as anonymous
// fall-through to a fresh state.
type TerminatedError struct {
	Reason string
	At     int64
}

func (e *TerminatedError) Error() string {
	return fmt.Sprintf("session terminated: %s", e.Reason)
}

// Store is the session port. Get populates ValidUntil from the store's idle/absolute expiry.
// Get returns domain.ErrNotFound for unknown sids
// and *TerminatedError for tombstones; infrastructure failures come back as
// wrapped driver errors (callers degrade per the auth chain rules).
// Renew extends the latest live record without replacing OAuth tokens.
type Store interface {
	Create(ctx context.Context, s *Session) (sid string, err error)
	Get(ctx context.Context, sid string) (*Session, error)
	Renew(ctx context.Context, sid string, activityAt int64) error
	Update(ctx context.Context, sid string, s *Session) error
	Destroy(ctx context.Context, sid string, reason string) error
}
