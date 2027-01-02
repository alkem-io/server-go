package collab

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

type WhiteboardEditor struct {
	origin string
	client *http.Client
	reads  *http.Client // current-content reads end with their caller: a render waits while the File service makes a size level
}

func (c *WhiteboardEditor) ReadWhiteboardScene(ctx context.Context, id uuid.UUID) (app.WhiteboardScene, error) {
	var scene app.WhiteboardScene
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.origin+"/internal/whiteboards/"+id.String()+"/scene", nil)
	if err != nil {
		return scene, err
	}
	logging.ForwardCorrelation(request)
	response, err := c.client.Do(request)
	if err != nil {
		return scene, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		return scene, domain.ErrNotFound
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&scene) != nil || scene.Elements == nil || scene.Files == nil {
		return app.WhiteboardScene{}, domain.ErrUnavailable
	}
	return scene, nil
}

func NewWhiteboardEditor(origin string) *WhiteboardEditor {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	reads := &http.Client{
		Transport:     &http.Transport{Protocols: protocols},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	client := *reads
	client.Timeout = 12 * time.Second
	return &WhiteboardEditor{origin: origin, client: &client, reads: reads}
}

func (c *WhiteboardEditor) EditWhiteboard(ctx context.Context, id uuid.UUID, edit app.WhiteboardEdit) (app.WhiteboardEditResult, error) {
	body, err := json.Marshal(edit)
	if err != nil {
		return app.WhiteboardEditResult{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+"/internal/whiteboards/"+id.String()+"/edit", bytes.NewReader(body))
	if err != nil {
		return app.WhiteboardEditResult{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	logging.ForwardCorrelation(request)
	// Once submitted, a lost response leaves the edit outcome unknown. Retrying
	// could duplicate an addition, even if the request context was cancelled.
	unknown := app.WhiteboardEditResult{Outcome: app.WhiteboardEditIndeterminate}
	response, err := c.client.Do(request)
	if err != nil {
		app.RequestLogger(ctx).Warn("whiteboard edit acknowledgment unavailable", zap.Error(err))
		return unknown, nil
	}
	defer func() { _ = response.Body.Close() }()
	var result app.WhiteboardEditResult
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&result) != nil || result.Outcome == "" {
		return unknown, nil
	}
	return result, nil
}
