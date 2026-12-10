package resolver

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
)

func (r *mutationResolver) ParkActor(ctx context.Context, id uuid.UUID, mode model.ParkMode) (*model.ParkResult, error) {
	if err := mounted(r.Svc.ActorLifecycle); err != nil {
		return nil, err
	}
	if mode == model.ParkModeScrub {
		return nil, &app.ParkingRefusal{Code: "SCRUB_NOT_AVAILABLE", Message: "Data removal is not available yet."}
	}
	if err := r.Svc.ActorLifecycle.Park(ctx, id, app.ParkMode(strings.ToLower(string(mode)))); err != nil {
		return nil, err
	}
	return &model.ParkResult{ID: id, Mode: mode}, nil
}

func (r *mutationResolver) RestoreActor(context.Context, uuid.UUID) (model.Actor, error) {
	return nil, app.ErrActorRestoreUnavailable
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
