package service

import (
	"context"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/port"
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
	collect     func(string)
	filesOwned  []uuid.UUID
	verifyOwner bool
}

func (s previewFileSource) asset(ctx context.Context, locator string, maxBytes int64) (previewAsset, error) {
	id, err := uuid.Parse(locator)
	if err != nil || id == uuid.Nil || locator != id.String() || id == s.checkpoint || s.bucket == uuid.Nil {
		return previewAsset{}, logging.Diagnostic("invalid saved preview asset locator")
	}
	if s.verifyOwner && !slices.Contains(s.filesOwned, id) {
		return previewAsset{}, logging.Diagnostic("preview asset is not referenced by its document")
	}
	file, err := s.files.LookupPreviewAsset(ctx, id)
	if err != nil {
		return previewAsset{}, err
	}
	if !eligiblePreviewAsset(file, id, s.bucket, maxBytes) {
		return previewAsset{}, logging.Diagnostic("preview asset is not an eligible owned image")
	}
	mime := file.MIME
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/svg+xml", "image/webp", "image/bmp", "image/avif":
	case "image/x-png":
		mime = "image/png"
	case "image/jpg", "image/jfif":
		mime = "image/jpeg"
	default:
		return previewAsset{}, logging.Diagnostic("unsupported saved preview image format")
	}
	raw, err := s.files.ReadPreviewAsset(ctx, file.ContentHash, file.Size)
	if err != nil {
		return previewAsset{}, err
	}
	if int64(len(raw)) != file.Size {
		return previewAsset{}, logging.Diagnostic("preview asset size did not match metadata")
	}
	return previewAsset{mime: mime, bytes: raw}, nil
}

func eligiblePreviewAsset(file port.PreviewFile, id, bucket uuid.UUID, maxBytes int64) bool {
	return file.ID == id && file.BucketID == bucket && !file.Temporary &&
		len(file.ContentHash) == 64 &&
		file.Size > 0 && file.Size <= maxBytes
}

// previewFileID reads the locator already encountered by the renderer. Older
// memos carry File download URLs, including the full URL from the legacy uploader.
func previewFileID(locator string) uuid.UUID {
	if file, err := uuid.Parse(locator); err == nil {
		return file
	}
	address, err := url.Parse(locator)
	if err != nil {
		return uuid.Nil
	}
	for _, prefix := range []string{"/api/files/", "/api/private/rest/storage/document/"} {
		if raw, ok := strings.CutPrefix(address.Path, prefix); ok {
			file, _ := uuid.Parse(raw)
			return file
		}
	}
	return uuid.Nil
}
