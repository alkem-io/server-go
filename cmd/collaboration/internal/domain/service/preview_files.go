package service

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/port"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service/whiteboardrender"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/logging"
)

// The variant is the reserved per-document slot as well as the output format selector.
type previewVariant string

const (
	previewFull     previewVariant = "whiteboard"
	previewMarkdown previewVariant = "markdown"
)

func (v previewVariant) mediaType() string {
	if v == previewMarkdown {
		return "text/plain"
	}
	return "image/png"
}

type previewAsset struct {
	mime  string
	bytes []byte
}

// One source bucket binds both asset reads and output lookup. Callers do not
// supply network locations, storage references or output IDs from scene data.
type previewFileSource struct {
	files       port.PreviewFiles
	bucket      uuid.UUID
	checkpoint  uuid.UUID
	origin      string
	filesOwned  []uuid.UUID
	verifyOwner bool
}

func (s previewFileSource) asset(ctx context.Context, locator string, maxBytes int64) (previewAsset, error) {
	fileID, ok := fileref.ParseAsset(locator, s.origin)
	id := fileID.ID
	if !ok || id == s.checkpoint || s.bucket == uuid.Nil {
		return previewAsset{}, logging.Diagnostic("invalid saved preview asset locator").Annotate(whiteboardrender.ErrInvalidScene)
	}
	if s.verifyOwner && !slices.Contains(s.filesOwned, id) {
		return previewAsset{}, logging.Diagnostic("preview asset is not referenced by its document").Annotate(whiteboardrender.ErrInvalidScene)
	}
	file, err := s.files.LookupPreviewAsset(ctx, id)
	if errors.Is(err, port.ErrPreviewFileMissing) {
		return previewAsset{}, logging.Diagnostic("saved preview image is missing").Wrap(whiteboardrender.ErrInvalidScene)
	}
	if err != nil {
		return previewAsset{}, logging.Diagnostic("look up stored whiteboard image").Wrap(err)
	}
	if file.Size > maxBytes {
		return previewAsset{}, logging.Diagnostic(fmt.Sprintf("stored whiteboard image %s of %d bytes exceeds maxSourceBytes %d",
			id, file.Size, maxBytes)).Annotate(whiteboardrender.ErrInvalidScene)
	}
	if !eligiblePreviewAsset(file, id, s.bucket, maxBytes) {
		return previewAsset{}, logging.Diagnostic("preview asset is not an eligible owned image").Annotate(whiteboardrender.ErrInvalidScene)
	}
	mime := file.MIME
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/svg+xml", "image/webp", "image/bmp", "image/avif":
	case "image/x-png":
		mime = "image/png"
	case "image/jpg", "image/jfif":
		mime = "image/jpeg"
	default:
		return previewAsset{}, logging.Diagnostic("unsupported saved preview image format").Annotate(whiteboardrender.ErrInvalidScene)
	}
	raw, err := s.files.ReadPreviewAsset(ctx, file.ContentHash, file.Size)
	if err != nil {
		return previewAsset{}, logging.Diagnostic("read stored whiteboard image bytes").Wrap(err)
	}
	if int64(len(raw)) != file.Size {
		return previewAsset{}, logging.Diagnostic("preview asset size did not match metadata").Annotate(whiteboardrender.ErrInvalidScene)
	}
	return previewAsset{mime: mime, bytes: raw}, nil
}

func eligiblePreviewAsset(file port.PreviewFile, id, bucket uuid.UUID, maxBytes int64) bool {
	return file.ID == id && file.BucketID == bucket && !file.Temporary &&
		len(file.ContentHash) == 64 &&
		file.Size > 0 && file.Size <= maxBytes
}
