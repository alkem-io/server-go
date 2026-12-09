package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

var ErrUnsupportedDocumentSession = errors.New("unsupported document session")
var ErrDocumentActionUnavailable = errors.New("document action unavailable")

// DocumentSessionState is what openDocument reads of a document for the bound actor: its READ and UPDATE_CONTENT, its
// engine and writable flag, the WOPI content file and the actor's display name and language (legacy
// collabora.document.resolver.queries.ts:39-82).
type DocumentSessionState struct {
	ID                 uuid.UUID
	Engine             string
	ContentFile        *uuid.UUID
	Readable, Editable bool
	FormatWritable     bool
	OwnedDraft         bool
	MultiUser          bool
	ActorName          string
	Language           string
}

type DocumentSessionResult struct {
	Kind, EditorURL, Token string
	ExpiresAt              time.Time
}

type DocumentSessionReader interface {
	DocumentSessionState(context.Context, uuid.UUID) (DocumentSessionState, error)
}

// WOPITokenRequest is the file container's token issue (legacy wopi.service.adapter.ts issueToken): the actor it issues for,
// the document's content file, the admitted editor mode, and the actor's display name and language.
type WOPITokenRequest struct {
	Actor, File     uuid.UUID
	ActorName, Lang string
	Editable        bool
}

type WOPIToken struct {
	AccessToken, WOPISrc, EditorURL string
	ExpiresAt                       time.Time
}

// WOPIEditor is the file container's moved wopi-service: it issues and validates the WOPI tokens and
// answers whether its save path is reachable (legacy wopi.service.adapter.ts checkHealth).
type WOPIEditor interface {
	IssueToken(context.Context, WOPITokenRequest) (WOPIToken, error)
	Available(context.Context) bool
}

type CollabSessions interface {
	EditorURL(context.Context, DocumentSessionState) (string, error)
	Mint(context.Context, DocumentSessionState, ActingIdentity, time.Time) (DocumentSessionResult, error)
}

const (
	engineWOPI = "wopi"
	engineYjs  = "yjs"
)

// Open is openDocument: a READ check, then a WOPI document's editor URL and token from the file container, passed through as
// legacy collaboraEditorUrl did, or a collab document's session minted by core; then
// recordOpen.
func (s *DocumentService) Open(ctx context.Context, id uuid.UUID) (DocumentSessionResult, error) {
	actor := ActorFrom(ctx)
	state, err := s.readable(ctx, id)
	if err != nil {
		return DocumentSessionResult{}, err
	}
	var result DocumentSessionResult
	switch state.Engine {
	case engineWOPI:
		result, err = s.openWOPI(ctx, actor, state)
	case engineYjs:
		result, err = s.openCollab(ctx, actor, state)
	default:
		err = ErrUnsupportedDocumentSession
	}
	if err == nil {
		err = s.recordOpen(ctx, actor, state)
	}
	if err != nil {
		return DocumentSessionResult{}, fmt.Errorf("open document %s: %w", id, err)
	}
	return result, nil
}

// recordOpen is openDocument's one write transaction, after the session: the creator's renewal of a draft it may edit
// and a WOPI document's document.opened.v1 fact (legacy published opened only for Collabora documents).
func (s *DocumentService) recordOpen(ctx context.Context, actor ActorContext, state DocumentSessionState) error {
	renew := state.OwnedDraft && state.Editable
	if !renew && state.Engine != engineWOPI {
		return nil
	}
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if renew {
			if err := tx.Documents().RenewDraft(ctx, state.ID); err != nil {
				return err
			}
		}
		if state.Engine != engineWOPI {
			return nil
		}
		event, err := DocumentOpened(state.ID, actor.Effective)
		if err != nil {
			return err
		}
		return tx.Enqueue(ctx, []kind.OutboxEvent{event})
	})
}

func (s *DocumentService) openWOPI(ctx context.Context, actor ActorContext, state DocumentSessionState) (DocumentSessionResult, error) {
	if s.WOPI == nil {
		return DocumentSessionResult{}, fmt.Errorf("WOPI editor is not configured: %w", domain.ErrUnavailable)
	}
	if state.ContentFile == nil {
		return DocumentSessionResult{}, fmt.Errorf("WOPI document without content: %w", domain.ErrNotFound)
	}
	request := WOPITokenRequest{Actor: actor.Effective, File: *state.ContentFile, Lang: state.Language,
		Editable: state.Editable && state.FormatWritable}
	if !actor.Anonymous {
		request.ActorName = state.ActorName
	}
	token, err := s.WOPI.IssueToken(ctx, request)
	if err != nil {
		return DocumentSessionResult{}, err
	}
	return DocumentSessionResult{Kind: "WOPI", EditorURL: token.EditorURL, Token: token.AccessToken, ExpiresAt: token.ExpiresAt}, nil
}

func (s *DocumentService) openCollab(ctx context.Context, actor ActorContext, state DocumentSessionState) (DocumentSessionResult, error) {
	if s.Collab == nil {
		return DocumentSessionResult{}, fmt.Errorf("collab sessions are not configured: %w", domain.ErrUnavailable)
	}
	var result DocumentSessionResult
	editor, err := s.Collab.EditorURL(ctx, state)
	if err == nil {
		result, err = s.Collab.Mint(ctx, state, ActingIdentity{Requester: actor.Requester, Effective: actor.Effective}, time.Now())
		result.EditorURL = editor
	}
	return result, err
}

type DocumentSaveHealthKey struct{}

// DocumentSaveHealth holds the operation's lazy WOPI health probe, shared by its document fields.
type DocumentSaveHealth struct {
	mu        sync.Mutex
	available *bool
}

// SaveServiceAvailable uses the engine and READ verdict from the actor-bound document face batch.
// Only WOPI documents have a save-service probe.
func (s *DocumentService) SaveServiceAvailable(ctx context.Context, state DocumentSessionState) (*bool, error) {
	if !state.Readable {
		return nil, fmt.Errorf("document %s: %w", state.ID, domain.ErrNotFound)
	}
	if state.Engine != engineWOPI {
		return nil, nil
	}
	memo, ok := ctx.Value(DocumentSaveHealthKey{}).(*DocumentSaveHealth)
	if !ok {
		memo = &DocumentSaveHealth{}
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if memo.available == nil {
		available := s.WOPI != nil && s.WOPI.Available(ctx)
		memo.available = &available
	}
	return memo.available, nil
}

// readable reads the document's session state and masks a document the bound actor cannot READ as absent.
func (s *DocumentService) readable(ctx context.Context, id uuid.UUID) (DocumentSessionState, error) {
	state, err := s.Sessions.DocumentSessionState(ctx, id)
	if err == nil && !state.Readable {
		err = domain.ErrNotFound
	}
	if err != nil {
		return DocumentSessionState{}, fmt.Errorf("document %s: %w", id, err)
	}
	return state, nil
}
