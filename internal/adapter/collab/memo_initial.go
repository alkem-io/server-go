package collab

import (
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

func (c *WhiteboardEditor) EncodeMemo(ctx context.Context, markdown string) ([]byte, error) {
	return c.initialize(ctx, "/internal/memos/initial-state", markdown, http.StatusOK)
}

func (c *WhiteboardEditor) PublishMissingPreview(ctx context.Context, document uuid.UUID) error {
	_, err := c.initialize(ctx, "/internal/documents/"+document.String()+"/missing-preview", "", http.StatusAccepted)
	return err
}

func (c *WhiteboardEditor) RefreshPreview(ctx context.Context, document uuid.UUID) error {
	_, err := c.initialize(ctx, "/internal/documents/"+document.String()+"/refresh-preview", "", http.StatusNoContent)
	return err
}

func (c *WhiteboardEditor) initialize(ctx context.Context, path, body string, status int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	logging.ForwardCorrelation(req)
	response, err := c.client.Do(req)
	if err != nil {
		return nil, domain.ErrUnavailable
	}
	defer func() { _ = response.Body.Close() }()
	switch response.StatusCode {
	case status:
		return io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	case http.StatusBadRequest:
		return nil, domain.ErrInvalid
	default:
		return nil, domain.ErrUnavailable
	}
}
