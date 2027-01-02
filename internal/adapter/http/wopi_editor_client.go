package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

// wopiHealthTimeout bounds the save-path health probe: a probe must answer unavailable when Collabora hangs, and the page
// request that asks has no deadline of its own. Kept by the maintainer on 2026-12-30 (#237); the value is legacy's
// checkHealth 6000 ms and has no measurement yet.
const wopiHealthTimeout = 6 * time.Second

// WOPIEditorClient is core's client of the file container's moved wopi-service: plain h2c on the file
// container's internal listener, with no service authentication.
type WOPIEditorClient struct {
	origin string
	client *http.Client
}

func NewWOPIEditorClient(origin string) *WOPIEditorClient {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &WOPIEditorClient{origin: origin, client: &http.Client{
		Transport:     &http.Transport{Protocols: protocols},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type wopiTokenRequest struct {
	Actor      uuid.UUID `json:"actor"`
	DocumentID uuid.UUID `json:"documentId"`
	ActorName  string    `json:"actorName,omitempty"`
	Lang       string    `json:"lang,omitempty"`
	Editable   bool      `json:"editable"`
}

type wopiTokenResponse struct {
	AccessToken    string `json:"accessToken"`
	AccessTokenTTL int64  `json:"accessTokenTTL"`
	WOPISrc        string `json:"wopiSrc"`
	EditorURL      string `json:"editorUrl"`
}

// IssueToken asks the file container for the actor's WOPI token on the content file; the token's expiry is accessTokenTTL,
// milliseconds since the epoch (the imported token_service.go). 403, 404, 422 and 503 are the imported handler's refusals.
func (c *WOPIEditorClient) IssueToken(ctx context.Context, request app.WOPITokenRequest) (app.WOPIToken, error) {
	body, _ := json.Marshal(wopiTokenRequest{Actor: request.Actor, DocumentID: request.File, ActorName: request.ActorName, Lang: request.Lang,
		Editable: request.Editable})
	resp, err := c.do(ctx, http.MethodPost, "/internal/wopi/token", body)
	if err != nil {
		return app.WOPIToken{}, fmt.Errorf("wopi token: %w: %w", domain.ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		return app.WOPIToken{}, fmt.Errorf("wopi token: %w", domain.ErrForbidden)
	case http.StatusNotFound:
		return app.WOPIToken{}, fmt.Errorf("wopi token: %w", domain.ErrNotFound)
	case http.StatusUnprocessableEntity:
		return app.WOPIToken{}, fmt.Errorf("wopi token: %w", app.ErrUnsupportedDocumentSession)
	case http.StatusServiceUnavailable:
		return app.WOPIToken{}, fmt.Errorf("wopi token: editor %w", domain.ErrUnavailable)
	default:
		return app.WOPIToken{}, fmt.Errorf("wopi token: unexpected status %d", resp.StatusCode)
	}
	var token wopiTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&token); err != nil {
		return app.WOPIToken{}, fmt.Errorf("wopi token response: %w", err)
	}
	if token.AccessToken == "" || token.EditorURL == "" || token.AccessTokenTTL <= 0 {
		return app.WOPIToken{}, fmt.Errorf("wopi token response is incomplete")
	}
	return app.WOPIToken{AccessToken: token.AccessToken, WOPISrc: token.WOPISrc, EditorURL: token.EditorURL,
		ExpiresAt: time.UnixMilli(token.AccessTokenTTL).UTC()}, nil
}

// Available is the side-effect-free health check of the WOPI save path: any failure is unavailable (legacy checkHealth).
func (c *WOPIEditorClient) Available(ctx context.Context) bool {
	started := time.Now()
	probe, cancel := context.WithTimeout(ctx, wopiHealthTimeout)
	defer cancel()
	resp, err := c.do(probe, http.MethodGet, "/internal/wopi/health", nil)
	if err != nil {
		if ctx.Err() == nil && errors.Is(probe.Err(), context.DeadlineExceeded) {
			app.RequestLogger(ctx).Warn("WOPI health probe stopped at its limit; save service reported unavailable",
				zap.Duration("limit", wopiHealthTimeout), zap.Duration("elapsed", time.Since(started)))
		}
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// SchedulePreview asks File to refresh an Office preview after the document transaction commits.
func (c *WOPIEditorClient) SchedulePreview(ctx context.Context, document uuid.UUID) error {
	resp, err := c.do(ctx, http.MethodPost, "/internal/wopi/documents/"+document.String()+"/refresh-preview", nil)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("office preview scheduling failed: HTTP %d", resp.StatusCode)
	}
	return nil
}

func (c *WOPIEditorClient) do(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	logging.ForwardCorrelation(req)
	return c.client.Do(req)
}
