package resolver

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
)

func (r *mutationResolver) Transfer(ctx context.Context, id, account uuid.UUID) (model.Node, error) {
	if err := mounted(r.Svc.SpaceWrites); err != nil {
		return nil, err
	}
	if err := r.Svc.SpaceWrites.Transfer(ctx, id, account); err != nil {
		return nil, err
	}
	return r.rereadNode(ctx, id)
}
