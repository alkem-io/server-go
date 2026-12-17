package app

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

var matrixSessionDeviceNamespace = uuid.MustParse("d70c649a-b44b-5769-b135-f482471fc037")

// MatrixSessionDeviceService maps a platform session's actor to the session's one Matrix device. The device is
// derived from the session alone, so every tab and app launch of a session shares it and none is counted.
type MatrixSessionDeviceService struct{}

func (s *MatrixSessionDeviceService) Admit(ctx context.Context, resolved SessionResolution) (uuid.UUID, error) {
	if !validMatrixSessionAdmission(ctx, resolved) {
		return uuid.Nil, domain.ErrKindUnbound
	}
	return uuid.NewSHA1(matrixSessionDeviceNamespace, []byte(resolved.SessionID)), nil
}

func validMatrixSessionAdmission(ctx context.Context, resolved SessionResolution) bool {
	actor := ActorFrom(ctx)
	return resolved.State == SessionValid && resolved.SessionID != "" && !actor.Anonymous &&
		actor.Requester != uuid.Nil && actor.Effective != uuid.Nil &&
		actor.Requester == resolved.Actor.Requester && actor.Effective == resolved.Actor.Effective
}
