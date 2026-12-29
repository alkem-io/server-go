package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

type PostDocumentRole string

const (
	PostDocumentContent         PostDocumentRole = "content"
	PostDocumentResponseDefault PostDocumentRole = "response_default"
)

func (role PostDocumentRole) valid() bool {
	return role == PostDocumentContent || role == PostDocumentResponseDefault
}

var (
	ErrInvalidDraftAdoption    = fmt.Errorf("AKB02: draft cannot be adopted: %w", domain.ErrInvalid)
	ErrCrossSpaceDraftAdoption = fmt.Errorf("AKB03: draft adoption requires the same destination space: %w", domain.ErrInvalid)
	ErrYjsCopyUnavailable      = fmt.Errorf("copying a whiteboard or memo requires a prepared snapshot: %w", domain.ErrUnavailable)
)

type StandaloneDraft struct {
	Space   uuid.UUID
	DocType string
}

type PostDocumentPolicy struct {
	Space                *uuid.UUID
	ContentKind          string
	ResponseTypes        []string
	ResponsePolicy       json.RawMessage
	ResponseParentTypes  []string
	ResponseParentPolicy json.RawMessage
	SlotOccupied         bool
}

func (p PostDocumentPolicy) admit(role PostDocumentRole, docType string, requireVacancy bool) error {
	switch {
	case role == PostDocumentContent && p.ContentKind != "document":
		return invalidPostDocument()
	case p.SlotOccupied && requireVacancy:
		return domain.ErrConflict
	}
	if role == PostDocumentResponseDefault {
		return AdmitPostResponseDocument(p.ResponseTypes, p.ResponsePolicy, docType)
	}
	if role == PostDocumentContent && p.ResponseParentPolicy != nil {
		return AdmitPostResponseDocument(p.ResponseParentTypes, p.ResponseParentPolicy, docType)
	}
	return nil
}

func invalidPostDocument() error {
	const detail = logging.Diagnostic("the destination post does not admit this document type and role")
	return &ValidationError{Message: detail.Error(), Cause: detail.Annotate(domain.ErrInvalid)}
}

// AdoptDraft installs the existing draft in a slot of the post being created in tx.
// It preserves the draft UUID and asks the evaluator for UPDATE on that draft.
func AdoptDraft(ctx context.Context, tx Transaction, draft, post uuid.UUID, role PostDocumentRole) error {
	if !role.valid() {
		return ErrInvalidDraftAdoption
	}
	documents := tx.Documents()
	if err := requireDemands(ctx, documents, draft, privilegeUpdate); err != nil {
		return adoptionError(err)
	}
	source, err := documents.StandaloneDraft(ctx, draft)
	if err != nil {
		return adoptionError(err)
	}
	destination, err := tx.DocumentCreation().State(ctx, ActorFrom(ctx).Effective, post, source.DocType, string(role))
	if err != nil {
		return adoptionError(err)
	}
	if destination.Post.Space == nil || !destination.Readable || !destination.Writable {
		return ErrInvalidDraftAdoption
	}
	if *destination.Post.Space != source.Space {
		return ErrCrossSpaceDraftAdoption
	}
	if !destination.Entitled || destination.Post.admit(role, source.DocType, true) != nil {
		return ErrInvalidDraftAdoption
	}
	adopted, err := documents.AdoptDraft(ctx, draft, post, source.Space, role, destination.Post.ContentKind)
	if err == nil && !adopted {
		return ErrInvalidDraftAdoption
	}
	return adoptionError(err)
}

func adoptionError(err error) error {
	if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrForbidden) || errors.Is(err, domain.ErrConflict) {
		return ErrInvalidDraftAdoption
	}
	return err
}

// CopyPostDocument creates a new document in a post slot after checking the source's READ.
func (s *DocumentService) CopyPostDocument(ctx context.Context, tx Transaction, source, post uuid.UUID, role PostDocumentRole) (uuid.UUID, error) {
	return s.copyPostDocument(ctx, tx, source, post, role, nil)
}

func (s *DocumentService) copyPostDocument(ctx context.Context, tx Transaction, source, post uuid.UUID, role PostDocumentRole, snapshot *preparedPostDocumentCopy) (uuid.UUID, error) {
	if !role.valid() {
		return uuid.Nil, invalidPostDocument()
	}
	return s.createInTx(ctx, tx, CreateDocumentInput{Parent: post, Role: string(role), Source: &source, postSnapshot: snapshot}, true)
}

// ReplacePostDocument reconciles a slot within the owning post write. A policy edit
// keeps a compatible document when the caller has omitted the slot operand.
func (s *DocumentService) ReplacePostDocument(ctx context.Context, tx Transaction, post uuid.UUID, role PostDocumentRole, input *CreateDocumentInput, keep *PostDocumentPolicy) (uuid.UUID, error) {
	if !role.valid() {
		return uuid.Nil, invalidPostDocument()
	}
	previous, err := tx.Documents().PostDocumentSlots(ctx, post, role)
	if err != nil {
		return uuid.Nil, err
	}
	var id uuid.UUID
	if input != nil {
		in := *input
		in.Parent, in.Role, in.Draft = post, string(role), false
		in.replacesSlot = true
		id, err = s.CreateInTx(ctx, tx, in)
		if err != nil {
			return uuid.Nil, err
		}
	}
	var ids []uuid.UUID
	for _, slot := range previous {
		if input != nil || keep == nil || keep.admit(role, slot.DocType, false) != nil {
			ids = append(ids, slot.ID)
		}
	}
	if err := retireDocuments(ctx, tx, ids, RemoveDocument); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

type PostDocumentSlot struct {
	ID      uuid.UUID
	Role    PostDocumentRole
	DocType string
	Staged  bool // a Yjs document with content: copied only from its prepared entry
}

// MovePostDocumentFiles runs after the owning post is reparented in tx.
// It returns the existing file IDs whose effective owner bucket changed.
func MovePostDocumentFiles(ctx context.Context, tx Transaction, post uuid.UUID) ([]uuid.UUID, error) {
	return tx.Documents().MovePostDocumentFiles(ctx, post)
}

func retireDocuments(ctx context.Context, tx Transaction, ids []uuid.UUID, mode DocumentRemoval) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := deleteDocumentsWithFacts(ctx, tx, ids, mode)
	return err
}
