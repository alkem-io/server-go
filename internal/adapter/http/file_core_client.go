package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

type FileCoreClient struct {
	origin string
	client *http.Client
}

func NewFileCoreClient(origin string, timeout time.Duration) (*FileCoreClient, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return nil, errors.New("core internal origin must be an in-cluster http origin")
	}
	if timeout <= 0 {
		return nil, errors.New("core internal client requires a positive timeout")
	}
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &FileCoreClient{
		origin: strings.TrimRight(origin, "/"),
		client: &http.Client{
			Transport:     &http.Transport{Protocols: protocols},
			Timeout:       timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (c *FileCoreClient) Close() { c.client.CloseIdleConnections() }

func (c *FileCoreClient) FileAccess(ctx context.Context, file uuid.UUID, input app.FileAccessRequest, actor uuid.UUID) error {
	body, err := c.call(ctx, http.MethodPost, "/internal/authz/file", http.Header{}, app.FileAuthzCheckRequest{File: file, Occurrence: &input, Actor: &actor})
	if err != nil {
		return err
	}
	var result app.FileAccessResult
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("core file access response: %w", err)
	}
	if !result.Allowed {
		return domain.ErrForbidden
	}
	return nil
}

// FileReadAs asks the file verdict for a stated actor (the WOPI routes; no credential is forwarded).
func (c *FileCoreClient) FileReadAs(ctx context.Context, file, actor uuid.UUID) (bool, error) {
	return c.allowedAs(ctx, "/internal/authz/file", app.FileAuthzCheckRequest{File: file, Actor: &actor})
}

// EntityPrivilegeAs asks the ordinary verdict of one privilege on one entity for a stated actor.
func (c *FileCoreClient) EntityPrivilegeAs(ctx context.Context, entity uuid.UUID, privilege string, actor uuid.UUID) (bool, error) {
	return c.allowedAs(ctx, "/internal/authz/entity", app.EntityAuthzCheckRequest{Entity: entity, Privilege: privilege, Actor: actor})
}

// allowedAs answers a stated-actor check: allowed, refused (403), or an error for anything else.
func (c *FileCoreClient) allowedAs(ctx context.Context, path string, input any) (bool, error) {
	body, err := c.call(ctx, http.MethodPost, path, http.Header{}, input)
	var failure *app.FileCoreFailure
	if errors.As(err, &failure) && failure.Status == http.StatusForbidden {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var result app.FileAccessResult
	if err := json.Unmarshal(body, &result); err != nil {
		return false, fmt.Errorf("core check response: %w", err)
	}
	return result.Allowed, nil
}

func (c *FileCoreClient) Snapshot(ctx context.Context, document uuid.UUID, token string, version int64, input app.InteractiveDocumentSnapshotRequest) (app.DocumentSnapshotResult, error) {
	headers := http.Header{"X-Alkemio-Document-Session": {token}, "If-Match": {strconv.FormatInt(version, 10)}}
	body, err := c.call(ctx, http.MethodPut, "/internal/documents/"+document.String()+"/snapshot", headers, input)
	if err != nil {
		return app.DocumentSnapshotResult{}, err
	}
	var result app.DocumentSnapshotResult
	if err := json.Unmarshal(body, &result); err != nil {
		return result, fmt.Errorf("core snapshot response: %w", err)
	}
	return result, nil
}

func (c *FileCoreClient) Rename(ctx context.Context, document uuid.UUID, token string, lock *string, input app.DocumentRenameRequest) (app.DocumentRenameResult, error) {
	headers := http.Header{"X-Alkemio-Document-Session": {token}}
	if lock != nil {
		headers.Set("X-WOPI-Lock", *lock)
	}
	body, err := c.call(ctx, http.MethodPost, "/internal/documents/"+document.String()+"/rename", headers, input)
	if err != nil {
		return app.DocumentRenameResult{}, err
	}
	var result app.DocumentRenameResult
	if err := json.Unmarshal(body, &result); err != nil {
		return result, fmt.Errorf("core rename response: %w", err)
	}
	return result, nil
}

func (c *FileCoreClient) PlaceCollaborationFiles(ctx context.Context, document, actor uuid.UUID, files []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	body, err := c.call(ctx, http.MethodPost, "/internal/collaboration/file-references", http.Header{},
		app.CollaborationFilePlacement{Document: document, Actor: actor, Files: files})
	var failure *app.FileCoreFailure
	if errors.As(err, &failure) && failure.Detail.Message != "" {
		return nil, fmt.Errorf("%s: %w", failure.Detail.Message, domain.ErrInvalid)
	}
	if err != nil {
		return nil, err
	}
	var placed map[uuid.UUID]uuid.UUID
	err = json.Unmarshal(body, &placed)
	return placed, err
}

func (c *FileCoreClient) call(ctx context.Context, method, path string, headers http.Header, input any) ([]byte, error) {
	body, _, status, err := c.exchange(ctx, method, path, headers, input)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		failure := &app.FileCoreFailure{Status: status}
		if err := json.Unmarshal(body, &failure.Detail); err != nil {
			return nil, fmt.Errorf("core file error response: %w", err)
		}
		return nil, failure
	}
	return body, nil
}

func (c *FileCoreClient) exchange(ctx context.Context, method, path string, headers http.Header, input any) ([]byte, http.Header, int, error) {
	var encoded bytes.Buffer
	if err := json.NewEncoder(&encoded).Encode(input); err != nil {
		return nil, nil, 0, fmt.Errorf("core file request: %w", err)
	}
	r, err := http.NewRequestWithContext(ctx, method, c.origin+path, &encoded) //nolint:gosec // Constructor pins the in-cluster core authority; only fixed internal paths; redirects disabled.
	if err != nil {
		return nil, nil, 0, fmt.Errorf("core file request: %w", err)
	}
	r.Header = headers
	r.Header.Set("Content-Type", "application/json")
	logging.ForwardCorrelation(r)
	response, err := c.client.Do(r) //nolint:gosec // Constructor pins the in-cluster core authority; only fixed internal paths; redirects disabled.
	if err != nil {
		return nil, nil, 0, fmt.Errorf("core file request: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, nil, 0, err
	}
	return body, response.Header, response.StatusCode, nil
}
