package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) DownloadFile(ctx context.Context, id uuid.UUID, occurrence app.FileAccessRequest, cachedHash *[32]byte) (app.FileDownload, error) {
	if s.transactionBound > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.transactionBound)
		defer cancel()
	}
	input := sqlc.DownloadFileParams{File: id, Owner: occurrence.Owner, Slot: occurrence.Slot}
	if cachedHash != nil {
		input.CachedHash = cachedHash[:]
	}
	rows, err := s.source.Unbound().DownloadFile(ctx, input)
	if err != nil {
		return app.FileDownload{}, mapErr(err)
	}
	if len(rows) == 0 || (occurrence.Owner != nil && !rows[0].HasOccurrence) {
		return app.FileDownload{}, domain.ErrNotFound
	}
	if len(rows) > 1 {
		return app.FileDownload{}, app.ErrFileOccurrenceAmbiguous
	}
	row := rows[0]
	file := app.FileDownload{BlobName: row.BlobName, Targets: row.Targets, Size: row.Size, MIME: row.Mime, OriginalName: row.OriginalName,
		Name: row.Name, Extension: row.Extension, DetectExtension: row.DetectExtension, Width: int(row.ImageWidth), Height: int(row.ImageHeight)}
	copy(file.Hash[:], row.ContentHash)
	return file, nil
}

// MediaReference reads the mxc locators whose media id is ref, as the bound service actor.
func (s *Store) MediaReference(ctx context.Context, ref string) ([]app.MediaReference, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.MediaReference, error) {
		rows, err := bound.q.MediaReferenceOccurrences(ctx, ref)
		if err != nil {
			return nil, err
		}
		found := make([]app.MediaReference, 0, len(rows))
		for _, row := range rows {
			found = append(found, app.MediaReference{Room: row.Room, File: row.FileID})
		}
		return found, nil
	})
}
