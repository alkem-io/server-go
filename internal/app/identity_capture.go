package app

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/identity"
)

type IdentityCaptureProvider interface {
	identity.Provider
	Identities(context.Context, string) (identity.Page, error)
}

type IdentityCaptureBinding struct {
	ActorID    uuid.UUID
	IdentityID uuid.UUID
	State      string
	EntityType AuthorizationEntityType
	ParkedMode string
}

type IdentityCaptureTx interface {
	CaptureBinding(context.Context) (IdentityCaptureBinding, error)
	ReconcileIdentityBinding(context.Context, bool, uuid.UUID) error
	RetireIdentityBinding(context.Context) error
	ApplyCapturedLifecycle(context.Context, IdentityCaptureHint, string, uuid.UUID) error
	// ProjectIdentity projects the observed identity; hint is the capture batch it answers, nil for the bootstrap walk.
	ProjectIdentity(context.Context, func(context.Context) (*identity.Identity, error), *IdentityCaptureHint) error
}

type IdentityCaptureRepository interface {
	IdentityCaptureBinding(context.Context, uuid.UUID) (IdentityCaptureBinding, error)
	IdentityCaptureBindings(context.Context) ([]IdentityCaptureBinding, error)
	WithIdentityCaptureWrite(context.Context, uuid.UUID, func(context.Context, IdentityCaptureTx) error) error
	IdentityCaptureBootstrap(context.Context) (*time.Time, error)
	CompleteIdentityCaptureBootstrap(context.Context, time.Time, time.Time, uuid.UUID) error
}

type IdentityCaptureService struct {
	Source            IdentityCaptureSource
	Repository        IdentityCaptureRepository
	Identities        IdentityCaptureProvider
	Registration      IdentityProvisioner
	Logger            *zap.Logger
	provisionRefusals atomic.Uint64
}
