package postgres

import (
	"context"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// StorageFiles is one Storage tab page in one read transaction: the resource's READ, then its listed files.
func (s *Store) StorageFiles(ctx context.Context, query app.StorageQuery) (bool, []app.StorageRow, int, error) {
	type page struct {
		readable bool
		rows     []app.StorageRow
		total    int
	}
	result, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (page, error) {
		readable, err := bound.q.StorageResource(ctx, query.Resource)
		if err != nil || !readable {
			return page{}, err
		}
		params := sqlc.StorageFilesParams{Resource: query.Resource, IncludeSubspaces: query.IncludeSubspaces, PageSize: query.Limit, Total: query.Total}
		if query.After != nil {
			params.AfterAt, params.AfterID = &query.After.At, &query.After.ID
		}
		rows, err := bound.q.StorageFiles(ctx, params)
		if err != nil {
			return page{}, err
		}
		listed := page{readable: true, rows: make([]app.StorageRow, 0, len(rows))}
		for _, row := range rows {
			listed.total = int(row.Total)
			if !row.Listed {
				continue
			}
			listed.rows = append(listed.rows, app.StorageRow{ID: row.ID, Bucket: row.BucketID, Mime: row.Mime, Name: row.Name,
				Size: row.Size, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt, CanName: row.CanName, CanAdmin: row.CanAdmin,
				OwnerManaged: row.OwnerManaged})
		}
		return listed, nil
	})
	if err != nil {
		return false, nil, 0, mapErr(err)
	}
	return result.readable, result.rows, result.total, nil
}
