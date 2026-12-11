package service

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service/whiteboardrender"
)

// WhiteboardPDF renders a whiteboard's current scene as a one-page PDF: the PNG its preview renders, assets read as the preview reads
// them.
func (m *Manager) WhiteboardPDF(ctx context.Context, id model.DocumentID) ([]byte, error) {
	meta, update, err := m.current(ctx, id, model.ContentTypeWhiteboard)
	if err != nil {
		return nil, err
	}
	doc, err := decodeProjection(ctx, id, update)
	if err != nil {
		return nil, err
	}
	defer doc.Destroy()
	checkpoint, _ := uuid.Parse(meta.ContentPointer)
	png, err := renderBoardPreview(ctx, doc, previewFileSource{files: m.deps.PreviewFiles, bucket: meta.StorageBucketID, checkpoint: checkpoint}, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSavedContent, err)
	}
	return whiteboardrender.PDF(ctx, png)
}
