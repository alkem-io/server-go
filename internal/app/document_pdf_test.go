package app_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type pdfSources map[uuid.UUID]app.DocumentPDFSource

func (s pdfSources) DocumentPDFSource(_ context.Context, id uuid.UUID) (app.DocumentPDFSource, error) {
	return s[id], nil
}

type unreadableFiles struct{}

func (unreadableFiles) OpenInternalFile(context.Context, uuid.UUID, func(int, int) (int, int)) (app.FileDownload, app.BlobReader, error) {
	return app.FileDownload{}, nil, domain.ErrUnavailable
}

// TestDocumentPDFPathsUnsetOrFailingAreUnavailable: a kind whose service is not configured, unreadable content and a renderer's
// own failure answer UNAVAILABLE; the configured paths are witnessed mounted in cmd/file.
func TestDocumentPDFPathsUnsetOrFailingAreUnavailable(t *testing.T) {
	board, office, content := uuid.New(), uuid.New(), uuid.New()
	pdfs := &app.DocumentPDFService{Repository: pdfSources{board: {DocType: "excalidraw", Engine: "yjs"},
		office: {DocType: "office_text", Engine: "wopi", Content: &content}}, Files: unreadableFiles{}}
	for _, id := range []uuid.UUID{board, office} {
		_, _, err := pdfs.Render(t.Context(), id)
		require.ErrorIs(t, err, domain.ErrUnavailable)
	}
	pdfs.Whiteboard = func(context.Context, uuid.UUID) (io.ReadCloser, error) { return nil, errors.New("renderer broke") }
	pdfs.Office = func(context.Context, string, io.Reader) (io.ReadCloser, error) { return nil, errors.New("unreached") }
	for _, id := range []uuid.UUID{board, office} {
		_, _, err := pdfs.Render(t.Context(), id)
		require.ErrorIs(t, err, domain.ErrUnavailable, "a renderer's own failure, unreadable content")
	}
}
