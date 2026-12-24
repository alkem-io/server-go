package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

// NeverAttachedFiles is one page of the 24-hour removal's candidates, after the given one in id order.
func (s *Store) NeverAttachedFiles(ctx context.Context, after *app.NeverAttachedFile) ([]app.NeverAttachedFile, error) {
	var cursor *uuid.UUID
	if after != nil {
		cursor = &after.ID
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.NeverAttachedFile, error) {
		rows, err := bound.q.NeverAttachedFiles(ctx, cursor)
		if err != nil {
			return nil, err
		}
		files := make([]app.NeverAttachedFile, 0, len(rows))
		for _, row := range rows {
			file := app.NeverAttachedFile{ID: row.ID, Bucket: row.BucketID}
			copy(file.Hash[:], row.ContentHash)
			files = append(files, file)
		}
		return files, nil
	})
}

// RemoveNeverAttachedFile removes one expired, never-attached file row. Its blob stays.
func (s *Store) RemoveNeverAttachedFile(ctx context.Context, file app.NeverAttachedFile) (bool, error) {
	removed, err := writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		return bound.q.RemoveNeverAttachedFile(ctx, file.ID)
	})
	return removed, mapErr(err)
}

// RemoveAbortedBlobs removes the rows of uploads that never committed their blob (#414). The bytes stay.
func (s *Store) RemoveAbortedBlobs(ctx context.Context) error {
	return mapErr(writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return bound.q.RemoveAbortedBlobs(ctx)
	}))
}
