package collabora

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
)

// ErrInvalidThumbnail is returned when Collabora's thumbnail or conversion endpoint
// responds with anything other than a successful body of the asked type.
var ErrInvalidThumbnail = errors.New("invalid collabora thumbnail response")

// ThumbnailClient renders document previews via Collabora's in-cluster
// POST /cool/get-thumbnail endpoint (port.ThumbnailRenderer).
type ThumbnailClient struct {
	collaboraURL string
	httpClient   *http.Client
}

// NewThumbnailClient creates a ThumbnailClient with no fixed per-request
// timeout — the caller's context is the only timeout source.
func NewThumbnailClient(collaboraURL string) *ThumbnailClient {
	return &ThumbnailClient{collaboraURL: strings.TrimSuffix(collaboraURL, "/"), httpClient: &http.Client{}}
}

// Render streams content into Collabora's "data" multipart part, returning
// the PNG stream the caller must close; neither leg is buffered.
func (c *ThumbnailClient) Render(ctx context.Context, extension string, content io.Reader) (io.ReadCloser, error) {
	return c.post(ctx, "/cool/get-thumbnail", "image/png", extension, content)
}

// ConvertToPDF streams an Office document through Collabora. Calc takes its scaling from the document's page
// styles, so spreadsheets go through a transient flat ODF copy. CODE answers with application/octet-stream.
func (c *ThumbnailClient) ConvertToPDF(ctx context.Context, extension string, content io.Reader) (io.ReadCloser, error) {
	switch extension {
	case "xlsx", "xls", "ods", "csv":
		flat, err := c.post(ctx, "/cool/convert-to/fods", "", extension, content)
		if err != nil {
			return nil, err
		}
		defer func() { _ = flat.Close() }()
		reader, writer := io.Pipe()
		defer func() { _ = reader.Close() }()
		go func() { _ = writer.CloseWithError(fitSpreadsheetWidth(writer, flat)) }()
		extension, content = "fods", reader
	}
	body, err := c.post(ctx, "/cool/convert-to/pdf", "", extension, content)
	if err != nil {
		return nil, err
	}
	pdf := bufio.NewReader(body)
	if head, err := pdf.Peek(5); err != nil || string(head) != "%PDF-" {
		_ = body.Close()
		return nil, fmt.Errorf("%w: /cool/convert-to/pdf answered no PDF", ErrInvalidThumbnail)
	}
	return struct {
		io.Reader
		io.Closer
	}{pdf, body}, nil
}

func (c *ThumbnailClient) post(ctx context.Context, path, answer, extension string, content io.Reader) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		part, err := mw.CreateFormFile("data", "source."+extension)
		if err == nil {
			_, err = io.Copy(part, content)
		}
		if err == nil {
			err = mw.Close()
		}
		_ = pw.CloseWithError(err)
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.collaboraURL+path, pr)
	if err != nil {
		return nil, fmt.Errorf("create collabora request %s: %w", path, err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("collabora request %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), answer) {
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("%w: %s status %d body %q", ErrInvalidThumbnail, path, resp.StatusCode, body)
	}
	return resp.Body, nil
}
