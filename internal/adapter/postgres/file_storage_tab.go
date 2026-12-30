package postgres

import (
	"context"
	"math"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// StorageFiles is one Storage tab page in one read transaction: the resource's READ, its buckets and the selected total, then
// rounds of files after the cursor (app.CollectPage, #237): only the files the caller may list leave a round, and the scan
// position stays in it.
func (s *Store) StorageFiles(ctx context.Context, query app.StorageQuery) (app.StorageListing, error) {
	result, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.StorageListing, error) {
		scope, err := bound.q.StorageScope(ctx, sqlc.StorageScopeParams{Resource: query.Resource, IncludeSubspaces: query.IncludeSubspaces, Total: query.Total})
		if err != nil || !scope.Readable {
			return app.StorageListing{}, err
		}
		listed := app.StorageListing{Readable: true, Total: int(scope.Total)}
		params := sqlc.StorageFilesRoundParams{Buckets: scope.Buckets}
		if query.After != nil {
			params.AfterAt, params.AfterID = &query.After.At, &query.After.ID
		}
		listed.Rows, listed.HasNext, err = app.CollectPage(ctx, int(query.Limit), func(ctx context.Context, span int) (app.RoundRead[app.StorageRow], error) {
			params.Span = int32(min(span, math.MaxInt32)) // #nosec G115 -- clamped to int32 here.
			rows, err := bound.q.StorageFilesRound(ctx, params)
			if err != nil {
				return app.RoundRead[app.StorageRow]{}, err
			}
			read := app.RoundRead[app.StorageRow]{Read: len(rows)}
			for _, row := range rows {
				if row.Listed {
					read.Rows = append(read.Rows, app.StorageRow{ID: row.ID, Bucket: row.BucketID, Mime: row.Mime, Name: row.Name,
						Size: row.Size, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt, CanName: row.CanName, CanAdmin: row.CanAdmin,
						OwnerManaged: row.OwnerManaged})
				}
			}
			if len(rows) > 0 {
				last := rows[len(rows)-1]
				params.AfterAt, params.AfterID = &last.CreatedAt, &last.ID
			}
			return read, nil
		})
		return listed, err
	})
	if err != nil {
		return app.StorageListing{}, mapErr(err)
	}
	return result, nil
}
