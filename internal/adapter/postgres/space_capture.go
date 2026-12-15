package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
)

func (s *Store) ReadCaptureSpaceKeys(ctx context.Context, parents []uuid.UUID, maxKeys int) ([]uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]uuid.UUID, error) {
		keys, err := bound.q.ReadSpaceCaptureKeys(ctx, sqlc.ReadSpaceCaptureKeysParams{Parents: parents, MaxKeys: int64(maxKeys)})
		return keys, mapErr(err)
	})
}
