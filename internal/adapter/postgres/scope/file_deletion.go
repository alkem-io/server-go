package scope

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
)

// TrustedFileDeletionQueries is the named, actor-free file eviction capability.
type TrustedFileDeletionQueries struct{ q *sqlc.Queries }

func (s *Source) WithTrustedFileDeletion(ctx context.Context, use func(context.Context, TrustedFileDeletionQueries) error) error {
	return run(ctx, s.pool, s.bound, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite}, func(ctx context.Context, tx *transaction) error {
		return use(ctx, TrustedFileDeletionQueries{q: sqlc.New(tx.tx)})
	})
}

func (q TrustedFileDeletionQueries) TrustedDeletableFile(ctx context.Context, id uuid.UUID) (sqlc.TrustedDeletableFileRow, error) {
	return q.q.TrustedDeletableFile(ctx, id)
}

func (q TrustedFileDeletionQueries) DetachFileReferences(ctx context.Context, args sqlc.DetachFileReferencesParams) ([]uuid.UUID, error) {
	return q.q.DetachFileReferences(ctx, args)
}

// MarkRoomChanges marks the rooms that showed an evicted Matrix avatar (#481).
func (q TrustedFileDeletionQueries) MarkRoomChanges(ctx context.Context, entities []uuid.UUID) error {
	return q.q.MarkRoomChanges(ctx, entities)
}

func (q TrustedFileDeletionQueries) DeleteFileRows(ctx context.Context, ids []uuid.UUID) (int64, error) {
	return q.q.DeleteFileRows(ctx, ids)
}
