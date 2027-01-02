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
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/port"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

// previewCallTimeout bounds each metadata read, preview create and preview replace on its own: they move small
// bodies, and a file service that accepts one and never answers would otherwise hold one of the preview worker's
// render goroutines.
const previewCallTimeout = 30 * time.Second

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
	var client http.Client
	if cfg.HTTPClient != nil {
		client = *cfg.HTTPClient
	}
	// A cold size level is made while its reader waits, and a large photo takes longer than a
	// fixed timer allows; content reads take the File service's own bound on making a level instead.
	client.Timeout = 0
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
	ctx, cancel := context.WithTimeout(ctx, previewCallTimeout)
	defer cancel()
	raw, _, err := f.exchange(ctx, http.MethodGet, path, "", nil, readAll)
	if err != nil {
		return port.PreviewFile{}, err
	}
	var file port.PreviewFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return port.PreviewFile{}, errors.New("invalid preview file metadata")
	}
	return file, nil
}

// ReadPreviewAsset reads bounded immutable bytes through the internal blob route, as the cached copy at level when one is named.
func (f *previewFiles) ReadPreviewAsset(ctx context.Context, hash, mime, level string, maxBytes int64) (string, []byte, error) {
	if len(hash) != 64 || strings.IndexFunc(hash, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	}) >= 0 || maxBytes <= 0 {
		return "", nil, errors.New("invalid asset hash or read bound")
	}
	// File bounds the making of a missing level by BlobObjectTimeout, and the read takes that bound too: the preview worker
	// has no caller to end a read that a File service accepted and never answers.
	ctx, cancel := context.WithTimeout(ctx, app.BlobObjectTimeout)
	defer cancel()
	path := "/internal/blob/" + hash + "/content"
	if level != "" {
		path += "?" + url.Values{"size": {level}, "mime": {mime}}.Encode()
	}
	raw, served, err := f.exchange(ctx, http.MethodGet, path, "", nil, maxBytes)
	if level == "" {
		served = mime
	}
	return served, raw, err
}

// ReplacePreview changes bytes behind the ID without allocating a new row.
func (f *previewFiles) ReplacePreview(ctx context.Context, id uuid.UUID, mediaType string, body []byte) error {
	if err := checkPreviewOutput(id, mediaType, body); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, previewCallTimeout)
	defer cancel()
	_, _, err := f.exchange(ctx, http.MethodPut, "/internal/file/"+id.String()+"/content", mediaType, body, 0)
	return err
}

func (f *previewFiles) CreatePreview(ctx context.Context, bucket uuid.UUID, mediaType string, body []byte) (uuid.UUID, error) {
	if err := checkPreviewOutput(bucket, mediaType, body); err != nil {
		return uuid.Nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, previewCallTimeout)
	defer cancel()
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

// exchange returns the body within its requested bound and the served content type: none when limit is 0, the whole
// body when it is readAll.
func (f *previewFiles) exchange(ctx context.Context, method, path, contentType string, data []byte, limit int64) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, method, f.base+path, bytes.NewReader(data))
	if err != nil {
		return nil, "", err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	logging.ForwardCorrelation(req)
	res, err := f.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = res.Body.Close() }()
	switch res.StatusCode {
	case http.StatusCreated:
		if method != http.MethodPost {
			return nil, "", errors.New("unexpected create status for preview read or replacement")
		}
	case http.StatusOK, http.StatusNoContent:
		if method == http.MethodPost {
			return nil, "", errors.New("missing created-preview response")
		}
	case http.StatusNotFound:
		return nil, "", logging.Diagnostic("preview file is missing").Annotate(port.ErrPreviewFileMissing)
	case http.StatusConflict:
		return nil, "", logging.Diagnostic("preview file mutation conflicts").Annotate(port.ErrPreviewFileConflict)
	default:
		return nil, "", logging.Diagnostic(fmt.Sprintf("preview file-service status %d", res.StatusCode))
	}
	switch limit {
	case 0:
		return nil, "", nil
	case readAll:
		raw, err := io.ReadAll(res.Body)
		return raw, res.Header.Get("Content-Type"), err
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(raw)) > limit {
		return nil, "", logging.Diagnostic("preview response exceeded byte bound").Annotate(port.ErrPreviewFileTooLarge)
	}
	return raw, res.Header.Get("Content-Type"), nil
}

var _ port.PreviewFiles = (*previewFiles)(nil)
