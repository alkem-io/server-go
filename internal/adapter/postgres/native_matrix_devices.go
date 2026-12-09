package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) LiveMatrixDeviceIDs(ctx context.Context) ([]string, error) {
	actor := app.ActorFrom(ctx)
	if actor.Anonymous || actor.KratosID == uuid.Nil || actor.Requester == uuid.Nil || actor.Effective == uuid.Nil {
		return nil, domain.ErrForbidden
	}
	return readValue(ctx, s, func(ctx context.Context, b *BoundStore) ([]string, error) {
		return b.q.NativeLiveMatrixDeviceIDs(ctx, sqlc.NativeLiveMatrixDeviceIDsParams{
			ProviderSubject: actor.KratosID, Requester: actor.Requester,
		})
	})
}
