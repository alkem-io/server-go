package collab

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

// WhiteboardPDF reads a whiteboard's current scene as a one-page PDF from collab's private listener.
func (c *WhiteboardEditor) WhiteboardPDF(ctx context.Context, id uuid.UUID) (io.ReadCloser, error) {
	return c.currentRead(ctx, "/internal/whiteboards/"+id.String()+"/pdf")
}

// MemoHTML reads a memo's current content as legacy's Tiptap HTML from collab's private listener.
func (c *WhiteboardEditor) MemoHTML(ctx context.Context, id uuid.UUID) ([]byte, error) {
	body, err := c.currentRead(ctx, "/internal/memos/"+id.String()+"/html")
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	return io.ReadAll(body)
}

// currentRead is one of collab's current-content reads, ended by its caller's context: 404 is ErrNotFound, 422 legacy's refusal with
// its message, any other answer or a transport failure UNAVAILABLE.
func (c *WhiteboardEditor) currentRead(ctx context.Context, path string) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.origin+path, nil)
	if err != nil {
		return nil, err
	}
	logging.ForwardCorrelation(request)
	response, err := c.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %w", path, domain.ErrUnavailable, err)
	}
	if response.StatusCode == http.StatusOK {
		return response.Body, nil
	}
	defer func() { _ = response.Body.Close() }()
	var refusal struct{ Error string }
	switch {
	case response.StatusCode == http.StatusNotFound:
		return nil, domain.ErrNotFound
	case response.StatusCode == http.StatusUnprocessableEntity && json.NewDecoder(response.Body).Decode(&refusal) == nil:
		return nil, &app.ValidationError{Message: refusal.Error, Cause: app.ErrValidation}
	}
	return nil, fmt.Errorf("%s: status %d: %w", path, response.StatusCode, domain.ErrUnavailable)
}
