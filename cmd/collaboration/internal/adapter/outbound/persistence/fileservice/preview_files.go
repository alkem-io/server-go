package fileservice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/port"
	"github.com/alkem-io/server-go/internal/logging"
)

type previewFiles struct {
	base   string
	client *http.Client
	actor  uuid.UUID
}

// NewPreviewFiles constructs a private derivative adapter that never follows redirects.
func NewPreviewFiles(cfg Config) (port.PreviewFiles, error) {
	base := strings.TrimRight(cfg.BaseURL, "/")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("preview file-service needs a trusted HTTP base URL")
	}
	// No client timeout: each call is bounded by its caller's context.
	client := http.Client{}
	if cfg.HTTPClient != nil {
		client = *cfg.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &previewFiles{base: base, client: &client, actor: cfg.Actor}, nil
}

// LookupPreviewAsset reads the provenance associated with an asset UUID.
func (f *previewFiles) LookupPreviewAsset(ctx context.Context, id uuid.UUID) (port.PreviewFile, error) {
	if id == uuid.Nil {
		return port.PreviewFile{}, errors.New("asset ID is required")
	}
	return f.metadata(ctx, "/internal/file/"+id.String()+"/meta")
}

func (f *previewFiles) metadata(ctx context.Context, path string) (port.PreviewFile, error) {
	raw, err := f.exchange(ctx, http.MethodGet, path, "", nil, readAll)
	if err != nil {
		return port.PreviewFile{}, err
	}
	var file port.PreviewFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return port.PreviewFile{}, errors.New("invalid preview file metadata")
	}
	return file, nil
}

// ReadPreviewAsset reads exactly the stated size of immutable bytes through the
// internal blob route.
func (f *previewFiles) ReadPreviewAsset(ctx context.Context, hash string, size int64) ([]byte, error) {
	if len(hash) != 64 || strings.IndexFunc(hash, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	}) >= 0 {
		return nil, errors.New("invalid asset hash")
	}
	if size <= 0 {
		return nil, fmt.Errorf("asset read needs the stored size, got %d", size)
	}
	return f.exchange(ctx, http.MethodGet, "/internal/blob/"+hash+"/content", "", nil, size)
}

// ReplacePreview changes bytes behind the ID without allocating a new row.
func (f *previewFiles) ReplacePreview(ctx context.Context, id uuid.UUID, mediaType string, body []byte) error {
	if err := checkPreviewOutput(id, mediaType, body); err != nil {
		return err
	}
	_, err := f.exchange(ctx, http.MethodPut, "/internal/file/"+id.String()+"/content", mediaType, body, 0)
	return err
}

func (f *previewFiles) CreatePreview(ctx context.Context, bucket uuid.UUID, mediaType string, body []byte) (uuid.UUID, error) {
	if err := checkPreviewOutput(bucket, mediaType, body); err != nil {
		return uuid.Nil, err
	}
	// maxFileSize 0: the bucket's own rules bound the file.
	return createFile(ctx, f.client, f.base, bucket.String(), f.actor, previewFilename(mediaType), mediaType, 0, true, body)
}

// checkPreviewOutput names the one cause that refuses a preview write.
func checkPreviewOutput(target uuid.UUID, mediaType string, body []byte) error {
	switch {
	case target == uuid.Nil:
		return errors.New("preview write needs a file or bucket ID")
	case previewFilename(mediaType) == "":
		return fmt.Errorf("unsupported preview media type %q", mediaType)
	case len(body) == 0:
		return errors.New("preview output is empty")
	}
	return nil
}

func previewFilename(mediaType string) string {
	switch mediaType {
	case "image/png":
		return "collaboration-preview.png"
	case "text/plain":
		return "collaboration-preview.md"
	default:
		return ""
	}
}

// readAll asks exchange for the whole response body.
const readAll int64 = -1

// exchange reads no body when limit is 0, the whole body when it is readAll, and
// otherwise exactly up to limit bytes, refusing a longer body.
func (f *previewFiles) exchange(ctx context.Context, method, path, contentType string, data []byte, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, f.base+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	logging.ForwardCorrelation(req)
	res, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	switch res.StatusCode {
	case http.StatusCreated:
		if method != http.MethodPost {
			return nil, errors.New("unexpected create status for preview read or replacement")
		}
	case http.StatusOK, http.StatusNoContent:
		if method == http.MethodPost {
			return nil, errors.New("missing created-preview response")
		}
	case http.StatusNotFound:
		return nil, logging.Diagnostic("preview file is missing").Annotate(port.ErrPreviewFileMissing)
	case http.StatusConflict:
		return nil, logging.Diagnostic("preview file mutation conflicts").Annotate(port.ErrPreviewFileConflict)
	default:
		return nil, logging.Diagnostic(fmt.Sprintf("preview file-service status %d", res.StatusCode))
	}
	switch limit {
	case 0:
		return nil, nil
	case readAll:
		return io.ReadAll(res.Body)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("file-service returned more than the stored size of %d bytes", limit)
	}
	return raw, nil
}

var _ port.PreviewFiles = (*previewFiles)(nil)
