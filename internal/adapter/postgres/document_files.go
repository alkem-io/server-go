package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// FileOccurrenceAccess is the per-download verdict. Alone it is one round trip (scope.Source.FileOccurrence); inside a
// caller's transaction or read scope it reads in that snapshot.
func (s *Store) FileOccurrenceAccess(ctx context.Context, _, file uuid.UUID, occurrence app.FileAccessRequest) (app.FileOccurrenceVerdict, error) {
	params := sqlc.CheckFileOccurrenceAccessParams{FileID: file, Owner: occurrence.Owner, Slot: occurrence.Slot}
	var row sqlc.CheckFileOccurrenceAccessRow
	var err error
	if _, scoped := ctx.Value(readScopeKey{}).(readScope); s.view == nil && !scoped {
		row, err = s.source.FileOccurrence(ctx, params)
		err = mapErr(err)
	} else {
		err = s.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
			var err error
			row, err = bound.q.CheckFileOccurrenceAccess(ctx, params)
			return mapErr(err)
		})
	}
	return app.FileOccurrenceVerdict{Readable: row.Readable, OwnerReadable: row.OwnerReadable, Matches: row.Matches}, err
}
