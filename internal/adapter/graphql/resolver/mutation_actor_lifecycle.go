package resolver

import (
	"context"
	"strings"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *mutationResolver) ParkActor(ctx context.Context, id uuid.UUID, mode model.ParkMode) (*model.ParkResult, error) {
	if err := mounted(r.Svc.ActorLifecycle); err != nil {
		return nil, err
	}
	if err := r.Svc.ActorLifecycle.Park(ctx, id, app.ParkMode(strings.ToLower(string(mode)))); err != nil {
		return nil, err
	}
	return &model.ParkResult{ID: id, Mode: mode}, nil
}

func (r *mutationResolver) RestoreActor(ctx context.Context, id uuid.UUID) (model.Actor, error) {
	if err := mounted(r.Svc.ActorLifecycle); err != nil {
		return nil, err
	}
	if err := r.Svc.ActorLifecycle.Restore(ctx, id); err != nil {
		return nil, err
	}
	operation := graphql.GetOperationContext(ctx)
	selections := graphql.GetFieldContext(ctx).Field.Selections
	node, headers, err := r.Svc.Boot.Node(ctx, id, nodeSelection(operation, selections))
	if err != nil {
		return nil, err
	}
	face, err := boundedNode(operation, selections, node, headers)
	if err != nil {
		return nil, err
	}
	actor, ok := face.(model.Actor)
	if !ok {
		return nil, domain.ErrNotFound
	}
	return actor, nil
}

func (r *mutationResolver) AdminResetUserSecondFactor(ctx context.Context, resetData model.AdminResetUserSecondFactorInput) (*model.AdminResetUserSecondFactorResult, error) {
	if err := mounted(r.Svc.SupportReset); err != nil {
		return nil, err
	}
	result, err := r.Svc.SupportReset.Reset(ctx, resetData.UserID, resetData.InvalidatePassword)
	if err != nil {
		return nil, err
	}
	types := make([]string, len(result.RemovedCredentialTypes))
	for i, method := range result.RemovedCredentialTypes {
		types[i] = string(method)
	}
	return &model.AdminResetUserSecondFactorResult{RemovedCredentialTypes: types, PasswordInvalidated: result.PasswordInvalidated, SessionsRevoked: *result.SessionsRevoked}, nil
}
