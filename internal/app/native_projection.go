package app

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type NativeProjectionService struct {
	Repository NativeProjectionRepository
}

func (s *NativeProjectionService) ProjectedNodes(ctx context.Context, query ProjectionQuery) ([]ProjectedNode, error) {
	if query.ActorID == entity.AnonymousActorID {
		actor := ActorFrom(ctx)
		if (query.IDs == nil && query.RootID == nil) || actor.Requester != entity.AnonymousActorID || actor.Effective != entity.AnonymousActorID {
			return nil, domain.ErrForbidden
		}
	} else if err := projectionActor(ctx, query.ActorID); err != nil {
		return nil, err
	}
	if query.RootID != nil && *query.RootID == uuid.Nil {
		return nil, domain.ErrInvalid
	}
	nodes, err := s.Repository.ProjectedNodes(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("project native nodes: %w", err)
	}
	return nodes, nil
}

func (s *NativeProjectionService) WorldReadable(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	if ids == nil {
		return nil, domain.ErrForbidden
	}
	readable, err := s.Repository.WorldReadable(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("annotate native world readability: %w", err)
	}
	return readable, nil
}

func projectionActor(ctx context.Context, id uuid.UUID) error {
	actor := ActorFrom(ctx)
	if id == entity.AnonymousActorID || actor.Anonymous || actor.Requester == uuid.Nil || actor.Effective == uuid.Nil || actor.Effective != id {
		return domain.ErrForbidden
	}
	return nil
}
