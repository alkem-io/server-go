package postgres

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) FileRepairCandidates(ctx context.Context, cursor uuid.UUID, dimensions bool, generic []string) ([]app.FileRepairCandidate, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.FileRepairCandidate, error) {
		rows, err := bound.q.FileRepairCandidates(ctx, sqlc.FileRepairCandidatesParams{Cursor: cursor, Dimensions: dimensions, GenericMime: generic})
		if err != nil {
			return nil, mapErr(err)
		}
		files := make([]app.FileRepairCandidate, 0, len(rows))
		for _, row := range rows {
			file := app.FileRepairCandidate{ID: row.ID, MIME: row.Mime, Name: row.Name, Blob: app.Blob{Name: row.BlobName, Size: row.Size}}
			copy(file.Blob.Hash[:], row.ContentHash)
			files = append(files, file)
		}
		return files, nil
	})
}

func (s *Store) FileRepairSources(ctx context.Context, hash [32]byte) ([]string, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]string, error) {
		return bound.q.BlobReadTargets(ctx, hash[:])
	})
}

func (s *Store) RepairFileMIME(ctx context.Context, file app.FileRepairCandidate, mime string, metadata json.RawMessage) (bool, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		count, err := bound.q.RepairFileMIME(ctx, sqlc.RepairFileMIMEParams{ID: file.ID, Hash: file.Blob.Hash[:],
			PreviousMime: file.MIME, OriginalName: file.Name, NextMime: mime, Metadata: metadata})
		return count > 0, err
	})
}
