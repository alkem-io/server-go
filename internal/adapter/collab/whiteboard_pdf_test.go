package collab_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/collab"
	"github.com/alkem-io/server-go/internal/domain"
)

// TestWhiteboardPDFWithoutAReachableCollab: a malformed origin never sends and an unreachable collab is UNAVAILABLE; collab's
// answers are witnessed through cmd/file's document PDF entry (cmd/file/document_pdf_test.go).
func TestWhiteboardPDFWithoutAReachableCollab(t *testing.T) {
	_, err := collab.NewWhiteboardEditor("http://bad\x7fhost").WhiteboardPDF(t.Context(), uuid.New())
	require.Error(t, err)
	_, err = collab.NewWhiteboardEditor("http://127.0.0.1:1").WhiteboardPDF(t.Context(), uuid.New())
	require.ErrorIs(t, err, domain.ErrUnavailable)
}
