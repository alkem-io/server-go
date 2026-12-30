package postgres

import (
	"context"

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
			params.Span = int32(span) // #nosec G115 -- a span is the page size plus one, doubled after each full round.
			rows, err := bound.q.StorageFilesRound(ctx, params)
			return app.SpanRead(rows, func(r sqlc.StorageFilesRoundRow) bool { return r.Listed },
				func(r sqlc.StorageFilesRoundRow) app.StorageRow {
					return app.StorageRow{ID: r.ID, Bucket: r.BucketID, Mime: r.Mime, Name: r.Name, Size: r.Size, CreatedBy: r.CreatedBy,
						CreatedAt: r.CreatedAt, CanName: r.CanName, CanAdmin: r.CanAdmin, OwnerManaged: r.OwnerManaged}
				},
				func(r sqlc.StorageFilesRoundRow) { params.AfterAt, params.AfterID = &r.CreatedAt, &r.ID }), err
		})
		return listed, err
	})
	if err != nil {
		return app.StorageListing{}, mapErr(err)
	}
	return result, nil
}
