package postgres

import (
	"context"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// StorageFiles is one Storage tab page in one read transaction: the resource's READ, its buckets and the selected total, then
// rounds of files after the cursor, the first as long as the page and each next twice the last, after the last file read,
// until the page holds its rows or the files end (#237): a file the caller may not list never takes a slot.
func (s *Store) StorageFiles(ctx context.Context, query app.StorageQuery) (bool, []app.StorageRow, int, error) {
	type page struct {
		readable bool
		rows     []app.StorageRow
		total    int
	}
	result, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (page, error) {
		scope, err := bound.q.StorageScope(ctx, sqlc.StorageScopeParams{Resource: query.Resource, IncludeSubspaces: query.IncludeSubspaces, Total: query.Total})
		if err != nil || !scope.Readable {
			return page{}, err
		}
		listed := page{readable: true, total: int(scope.Total), rows: make([]app.StorageRow, 0, query.Limit)}
		params := sqlc.StorageFilesRoundParams{Buckets: scope.Buckets, Span: query.Limit}
		if query.After != nil {
			params.AfterAt, params.AfterID = &query.After.At, &query.After.ID
		}
		for {
			rows, err := bound.q.StorageFilesRound(ctx, params)
			if err != nil {
				return page{}, err
			}
			for _, row := range rows {
				if row.Listed && len(listed.rows) < int(query.Limit) {
					listed.rows = append(listed.rows, app.StorageRow{ID: row.ID, Bucket: row.BucketID, Mime: row.Mime, Name: row.Name,
						Size: row.Size, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt, CanName: row.CanName, CanAdmin: row.CanAdmin,
						OwnerManaged: row.OwnerManaged})
				}
			}
			if len(rows) < int(params.Span) || len(listed.rows) == int(query.Limit) {
				return listed, nil
			}
			last := rows[len(rows)-1]
			params.AfterAt, params.AfterID, params.Span = &last.CreatedAt, &last.ID, params.Span*2
		}
	})
	if err != nil {
		return false, nil, 0, mapErr(err)
	}
	return result.readable, result.rows, result.total, nil
}
