package resolver

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
)

func (r *mutationResolver) UpsertStage(ctx context.Context, owner uuid.UUID, input model.StageInput) (model.Node, error) {
	settings, err := inputObject(input.Settings)
	if err != nil {
		return nil, err
	}
	if err := r.Svc.Post.UpsertStage(ctx, owner, app.StageWriteInput{
		ID: input.ID, Name: input.Name, Description: input.Description, Settings: settings,
	}); err != nil {
		return nil, err
	}
	return r.rereadNode(ctx, owner)
}

func (r *mutationResolver) DeleteStage(ctx context.Context, id uuid.UUID) (model.Node, error) {
	owner, err := r.Svc.Post.DeleteStage(ctx, id)
	if err != nil {
		return nil, err
	}
	return r.rereadNode(ctx, owner)
}

func (r *mutationResolver) ReorderStages(ctx context.Context, input model.ReorderInput) (model.Node, error) {
	if err := r.Svc.Post.ReorderStages(ctx, input.Parent, input.Ids); err != nil {
		return nil, err
	}
	return r.rereadNode(ctx, input.Parent)
}

func (r *mutationResolver) SetCurrentStage(ctx context.Context, space, stage uuid.UUID) (*model.Space, error) {
	if err := r.Svc.Post.SetCurrentStage(ctx, space, stage); err != nil {
		return nil, err
	}
	return r.rereadSpace(ctx, space)
}
