package app

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

var matrixSessionDeviceNamespace = uuid.MustParse("d70c649a-b44b-5769-b135-f482471fc037")

// MatrixSessionDeviceService gives every client instance of one platform session the same Matrix device. The
// instance is checked but not counted: the device is derived from the session alone, so how many tabs or app
// launches a session has had never limits chat.
type MatrixSessionDeviceService struct{}

func (s *MatrixSessionDeviceService) Admit(ctx context.Context, resolved SessionResolution, instance uuid.UUID) (uuid.UUID, error) {
	if !validMatrixSessionAdmission(ctx, resolved, instance) {
		return uuid.Nil, domain.ErrKindUnbound
	}
	return uuid.NewSHA1(matrixSessionDeviceNamespace, []byte(resolved.SessionID)), nil
}

func validMatrixSessionAdmission(ctx context.Context, resolved SessionResolution, instance uuid.UUID) bool {
	actor := ActorFrom(ctx)
	return resolved.State == SessionValid && resolved.SessionID != "" && instance != uuid.Nil && !actor.Anonymous &&
		actor.Requester != uuid.Nil && actor.Effective != uuid.Nil &&
		actor.Requester == resolved.Actor.Requester && actor.Effective == resolved.Actor.Effective
}
