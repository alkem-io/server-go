package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service/whiteboardrender"
	"github.com/alkem-io/server-go/internal/logging"
)

// ErrWhiteboardPDF is a user-actionable refusal to sign an incomplete rendition.
const ErrWhiteboardPDF = logging.Diagnostic("This whiteboard cannot be prepared for signing. Reduce the size of its images or remove unreadable content, then try again.")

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
	source := previewFileSource{files: m.deps.PreviewFiles, bucket: meta.StorageBucketID, checkpoint: checkpoint, origin: m.deps.FileOrigin}
	if m.deps.PreviewMetadata != nil {
		document, err := uuid.Parse(string(id))
		if err != nil {
			return nil, err
		}
		source.filesOwned, err = m.deps.PreviewMetadata.FileIDs(ctx, document)
		if err != nil {
			return nil, err
		}
		source.verifyOwner = true
	}
	png, err := whiteboardrender.Render(ctx, doc, source.load)
	if errors.Is(err, whiteboardrender.ErrInvalidScene) || (errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil) {
		m.logger.Warn("whiteboard PDF refused", logging.ErrorDetails(err))
		return nil, fmt.Errorf("%w: %w", ErrWhiteboardPDF, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSavedContent, err)
	}
	return whiteboardrender.PDF(ctx, png)
}
