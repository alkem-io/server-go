package session

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// IssueGuest creates a tokenless session for a guest admitted by offer exchange.
func (p Policy) IssueGuest(ctx context.Context, store Store, actorID uuid.UUID) (string, error) {
	now := time.Now()
	absolute := now.Add(p.GuestAbsoluteTTL).Unix()
	return store.Create(ctx, &Session{
		ActorID: actorID, CreatedAt: now.Unix(), ExpiresAt: absolute, AbsoluteExpiresAt: absolute,
	})
}
