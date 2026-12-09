package app

import (
	"context"

	"github.com/google/uuid"
)

type ServiceActors interface {
	ServiceActor(ctx context.Context, handle string) (uuid.UUID, error)
}
