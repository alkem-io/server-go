package resolver

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
)

func (r *mutationResolver) SetPromotion(ctx context.Context, id uuid.UUID, promote bool) (*model.PromoteResult, error) {
	if err := mounted(r.Svc.Promotion); err != nil {
		return nil, err
	}
	if err := r.Svc.Promotion.Set(ctx, id, promote); err != nil {
		return nil, err
	}
	return &model.PromoteResult{ID: id, Promote: promote}, nil
}

func (r *agentResolver) Promote(_ context.Context, obj *model.Agent) (*bool, error) {
	if obj.Header == nil {
		return nil, nil
	}
	return obj.Header.Promote, nil
}
