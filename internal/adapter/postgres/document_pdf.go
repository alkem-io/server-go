package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

// DocumentPDFSource reads a document's kind, engine, content file and name; none is ErrNotFound.
func (s *Store) DocumentPDFSource(ctx context.Context, id uuid.UUID) (app.DocumentPDFSource, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.DocumentPDFSource, error) {
		row, err := bound.q.DocumentPDFSource(ctx, id)
		return app.DocumentPDFSource{DocType: row.DocType, Engine: row.Engine, Content: row.ContentFileID, Name: row.DisplayName}, mapErr(err)
	})
}
