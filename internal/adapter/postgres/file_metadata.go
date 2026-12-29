package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// RenameFile is the kept internal PATCH's one transaction: the file read, decide, and the new name stored only when decide
// admits a change.
func (s *Store) RenameFile(ctx context.Context, file uuid.UUID, name string, decide func(app.NamedFile) (bool, error)) (app.NamedFile, error) {
	named, err := writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.NamedFile, error) {
		row, err := bound.q.RenamableFile(ctx, file)
		if err != nil {
			return app.NamedFile{}, err
		}
		named := app.NamedFile{ID: file, Bucket: row.BucketID, Name: row.Name, Deleted: row.AttachmentState == "deleted",
			ImageWidth: intOf(row.ImageWidth), ImageHeight: intOf(row.ImageHeight)}
		changed, err := decide(named)
		if err != nil || !changed {
			return named, err
		}
		named.Name = name
		return named, bound.q.RenameFile(ctx, sqlc.RenameFileParams{ID: file, Name: name})
	})
	return named, mapErr(err)
}

// intOf is an image dimension from content_metadata; a file without one reads 0, which no image has.
func intOf(value int32) *int {
	if value == 0 {
		return nil
	}
	converted := int(value)
	return &converted
}

// RenameContentDocument renames a document and its content file in one transaction.
func (s *Store) RenameContentDocument(ctx context.Context, file uuid.UUID, displayName, fileName string) (bool, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		id, err := bound.q.RenameContentDocument(ctx, sqlc.RenameContentDocumentParams{File: file, DisplayName: displayName, FileName: fileName})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, mapErr(err)
		}
		return true, app.EntityChanged(ctx, &transaction{BoundStore: bound}, id)
	})
}

// ContentDocumentOf names the one document whose content the file is; none or several answer domain.ErrNotFound. It
// reads the rows of one table by key and asks nothing of an actor, so the one statement carries no actor binding.
func (s *Store) ContentDocumentOf(ctx context.Context, file uuid.UUID) (uuid.UUID, error) {
	documents, err := unboundQueries(s.source).ContentDocumentsOf(ctx, file)
	switch {
	case err != nil:
		return uuid.Nil, mapErr(err)
	case len(documents) != 1:
		return uuid.Nil, fmt.Errorf("file %s is the content of %d documents: %w", file, len(documents), domain.ErrNotFound)
	}
	return documents[0], nil
}
