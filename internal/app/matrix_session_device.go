package app

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/session"
)

var ErrMatrixClientInstanceLimit = errors.New("chat client instance limit reached")

var matrixSessionDeviceNamespace = uuid.MustParse("d70c649a-b44b-5769-b135-f482471fc037")

type MatrixSessionPolicy struct {
	MaxDevices int
	IdleWindow time.Duration
}

type MatrixSessionDeviceService struct {
	Policy    MatrixSessionPolicy
	Instances session.InstanceStore
}

func (s *MatrixSessionDeviceService) Admit(ctx context.Context, resolved SessionResolution, instance uuid.UUID) (uuid.UUID, error) {
	if !validMatrixSessionAdmission(ctx, resolved, instance) {
		return uuid.Nil, domain.ErrKindUnbound
	}
	admission, err := s.Instances.AdmitInstance(ctx, resolved.SessionID, instance, s.Policy.MaxDevices, s.Policy.IdleWindow)
	if err != nil {
		return uuid.Nil, err
	}
	if admission == session.InstanceAtLimit {
		return uuid.Nil, ErrMatrixClientInstanceLimit
	}
	return uuid.NewSHA1(matrixSessionDeviceNamespace, []byte(resolved.SessionID)), nil
}

func (s *MatrixSessionDeviceService) Release(ctx context.Context, resolved SessionResolution, instance uuid.UUID) error {
	if !validMatrixSessionAdmission(ctx, resolved, instance) {
		return domain.ErrKindUnbound
	}
	return s.Instances.ReleaseInstance(ctx, resolved.SessionID, instance)
}

func validMatrixSessionAdmission(ctx context.Context, resolved SessionResolution, instance uuid.UUID) bool {
	actor := ActorFrom(ctx)
	return resolved.State == SessionValid && resolved.SessionID != "" && instance != uuid.Nil && !actor.Anonymous &&
		actor.Requester != uuid.Nil && actor.Effective != uuid.Nil &&
		actor.Requester == resolved.Actor.Requester && actor.Effective == resolved.Actor.Effective
}
