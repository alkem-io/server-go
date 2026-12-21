// Package coreauth is the WOPI service's authorization adapter after the move into the file container: it asks core's two
// internal check routes with the stated actor instead of the
// legacy authorization-evaluation service. Plain h2c inside the cluster, no service authentication.
package coreauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/port"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/logging"
)

// AuthService answers the imported CheckPrivilege: "read" is the file verdict on the file, a content change the ordinary
// verdict on its document, each for the stated actor.
type AuthService struct {
	origin    string
	client    *http.Client
	documents app.ContentDocuments
	// system is the file container's actor: a WOPI callback carries its token's actor, not an app actor, so the content
	// document lookup reads as the container.
	system uuid.UUID
	// FreshReads asks "read" as the ordinary verdict on the content document as well: core reuses a file verdict for
	// a few seconds, which the re-check of a stored token must not be answered from.
	FreshReads bool
}

func New(origin string, timeout time.Duration, documents app.ContentDocuments, system uuid.UUID) *AuthService {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &AuthService{origin: strings.TrimRight(origin, "/"),
		client:    &http.Client{Transport: &http.Transport{Protocols: protocols}, Timeout: timeout},
		documents: documents, system: system}
}

// anonymous is the actor id the gateway's forward-auth states for a request without a session (middleware.ForwardAuthActor).
var anonymous = uuid.Nil.String()

func (s *AuthService) CheckPrivilege(ctx context.Context, actorID, privilege, file string) (*port.AuthResult, error) {
	cached := privilege == "read" && !s.FreshReads // core may answer from a file verdict it holds
	switch {
	case cached && actorID == anonymous:
		// no stated actor: core answers for the anonymous actor
		return s.ask(ctx, "/internal/authz/file", map[string]string{"file": file})
	case cached:
		return s.ask(ctx, "/internal/authz/file", map[string]string{"file": file, "actor": actorID})
	case actorID == anonymous && (privilege == "update-content" || privilege == "update"):
		return &port.AuthResult{Allowed: false, Reason: "an anonymous actor changes nothing"}, nil
	case privilege == "update-content" || privilege == "update" || privilege == "read":
		if actorID == anonymous { // only "read" reaches here without a stated actor
			actorID = entity.AnonymousActorID.String()
		}
		id, err := uuid.Parse(file)
		if err != nil {
			return &port.AuthResult{Allowed: false, Reason: "not a file id"}, nil
		}
		document, err := s.documents.ContentDocumentOf(app.WithActor(ctx, app.ActorContext{Requester: s.system, Effective: s.system}), id)
		if errors.Is(err, domain.ErrNotFound) {
			// zero or several content documents refuse
			return &port.AuthResult{Allowed: false, Reason: err.Error()}, nil
		}
		if err != nil {
			return nil, err
		}
		return s.ask(ctx, "/internal/authz/entity", map[string]string{"entity": document.String(),
			"privilege": strings.ToUpper(strings.ReplaceAll(privilege, "-", "_")), "actor": actorID})
	default:
		return nil, fmt.Errorf("unknown WOPI privilege %q", privilege)
	}
}

func (s *AuthService) ask(ctx context.Context, path string, body map[string]string) (*port.AuthResult, error) {
	raw, _ := json.Marshal(body) // a string map always encodes
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.origin+path, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	logging.ForwardCorrelation(request)
	response, err := s.client.Do(request) //nolint:gosec // core's configured internal origin
	if err != nil {
		return nil, fmt.Errorf("core authorization check: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	switch response.StatusCode {
	case http.StatusOK:
		var result struct {
			Allowed bool `json:"allowed"`
		}
		if err := json.Unmarshal(answer, &result); err != nil {
			return nil, fmt.Errorf("core authorization answer: %w", err)
		}
		return &port.AuthResult{Allowed: result.Allowed}, nil
	case http.StatusForbidden:
		return &port.AuthResult{Allowed: false, Reason: "forbidden"}, nil
	default:
		return nil, fmt.Errorf("core authorization check answered %d", response.StatusCode)
	}
}
