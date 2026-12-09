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

// ConvertToPDF is Collabora's Conversion API to PDF for an Office document's content, streamed as Render streams it
// (Writer, Calc, Impress and Draw convert, sdk.collaboraonline.com/docs/conversion_api.html).
// ConvertToPDF is Collabora's conversion of an Office document to PDF. Collabora (CODE 26.04) answers it as
// application/octet-stream, so the answer is taken by its own PDF header, not by its content type.
func (c *ThumbnailClient) ConvertToPDF(ctx context.Context, extension string, content io.Reader) (io.ReadCloser, error) {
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
