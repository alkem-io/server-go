package resolver

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *mutationResolver) DeleteSpace(ctx context.Context, id uuid.UUID) (*model.DeleteResult, error) {
	parent, err := r.Svc.SpaceCreate.DeleteSpace(ctx, id)
	if err != nil {
		return nil, err
	}
	return r.deleteResult(ctx, id, parent)
}

func (r *mutationResolver) MoveSpace(ctx context.Context, id, parent uuid.UUID, account *uuid.UUID, autoInvite *bool, message *string) (*model.Space, error) {
	if err := r.Svc.SpaceWrites.MoveSpace(ctx, id, parent, account, autoInvite != nil && *autoInvite, message); err != nil {
		return nil, err
	}
	return r.rereadSpace(ctx, id)
}

func (r *mutationResolver) ConvertAgentKnowledge(ctx context.Context, agent uuid.UUID) (*model.Agent, error) {
	if err := r.Svc.SpaceWrites.ConvertAgentKnowledge(ctx, agent); err != nil {
		return nil, err
	}
	node, err := r.rereadNode(ctx, agent)
	if err != nil {
		return nil, err
	}
	target, ok := node.(*model.Agent)
	if !ok {
		return nil, domain.ErrNotFound
	}
	return target, nil
}
