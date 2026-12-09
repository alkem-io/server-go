package app

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

type MatrixAccess struct {
	UserID         string
	SessionBaseURL string
	ExpiresAt      time.Time
}

type MatrixAccessService struct {
	UserID         func(uuid.UUID) string
	SessionBaseURL string
}

func (s *MatrixAccessService) Metadata(ctx context.Context) (*MatrixAccess, error) {
	if s == nil { // a binary without the Matrix boundary serves no Matrix access
		return nil, nil
	}
	actor := ActorFrom(ctx)
	if actor.Anonymous {
		return nil, nil
	}
	resolution, ok := SessionResolutionFrom(ctx)
	if !ok || resolution.State != SessionValid || resolution.ExpiresAt.IsZero() ||
		actor.Requester == uuid.Nil || actor.Effective == uuid.Nil ||
		resolution.Actor.Requester != actor.Requester || resolution.Actor.Effective != actor.Effective {
		return nil, fmt.Errorf("matrix metadata requires a verified session resolution: %w", ErrActorUnbound)
	}
	return &MatrixAccess{UserID: s.UserID(resolution.Actor.Effective), SessionBaseURL: s.SessionBaseURL, ExpiresAt: resolution.ExpiresAt}, nil
}
