package app

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

var ErrInvalidDraftTTL = fmt.Errorf("documents/draft_ttl requires a positive finite duration: %w", domain.ErrUnavailable)

// UpdateDocumentInput is updateDocument: the About and its facets, and the content update policy, the
// content_update fact the rules read (legacy updateWhiteboard contentUpdatePolicy), one of owner, admins, contributors.
type UpdateDocumentInput struct {
	ID           uuid.UUID
	Profile      *ProfilePatch
	Facets       []AttributeInput
	UpdatePolicy *string
}

type DocumentRemoval uint8

const (
	RemoveDocument DocumentRemoval = iota
	SweepDraft
	SupersedeTemplateDocument
)

type DocumentWriteRepository interface {
	BoundAuthorization
	// UpdateDocument writes the About text, a WOPI document's content file name and the policy fact, and returns the document type.
	UpdateDocument(ctx context.Context, id uuid.UUID, profile *ProfilePatch, policy *string) (string, error)
	// DeleteDocuments tombstones the documents and answers their parents in input order. In sweep mode ErrDraftNotExpired rolls back a
	// removal when the draft is gone or its expiry and inactivity predicates no longer hold.
	DeleteDocuments(ctx context.Context, ids []uuid.UUID, mode DocumentRemoval) ([]uuid.UUID, error)
	// RenewDraft sets a draft's expiry to now plus the platform's documents/draft_ttl; an absent or non-positive setting
	// is an error.
	RenewDraft(ctx context.Context, id uuid.UUID) error
	// CreateDocument writes the document entity, profile and row, a draft expiring after documents/draft_ttl.
	CreateDocument(ctx context.Context, document NewDocument) (uuid.UUID, error)
	// ExpiredDrafts answers a page of drafts past their expiry and their grace; a documents/draft_ttl that is not a positive
	// duration is an error.
	ExpiredDrafts(ctx context.Context) ([]uuid.UUID, error)
	// DocumentUploadTarget reads the state of a document and its backing file.
	DocumentUploadTarget(ctx context.Context, document uuid.UUID, mime string) (DocumentUploadTarget, error)
	ReadableFileSources(ctx context.Context, files []uuid.UUID) ([]uuid.UUID, error)
	WhiteboardImportAssets(ctx context.Context, board uuid.UUID, sources []uuid.UUID) (WhiteboardImportDestination, error)
	AttachWhiteboardImportAssets(ctx context.Context, board uuid.UUID, sources, staged []uuid.UUID) (map[uuid.UUID]uuid.UUID, error)
	// AttachContent copies an admitted file into the new document's bucket and attaches it with its file reference.
	AttachContent(ctx context.Context, id, file, author uuid.UUID, assets map[uuid.UUID]uuid.UUID, pins map[uuid.UUID]FilePin) (DocumentContentFile, error)
	StandaloneDraft(ctx context.Context, draft uuid.UUID) (StandaloneDraft, error)
	AdoptDraft(ctx context.Context, draft, post, space uuid.UUID, role PostDocumentRole, postKind string) (bool, error)
	PostDocumentSlots(ctx context.Context, post uuid.UUID, roles ...PostDocumentRole) ([]PostDocumentSlot, error)
	MovePostDocumentFiles(ctx context.Context, post uuid.UUID) ([]uuid.UUID, error)
}

// Update edits a document under UPDATE for every document kind (legacy updateWhiteboard), each
// facet also under its declared write privilege, in one transaction.
func (s *DocumentService) Update(ctx context.Context, in UpdateDocumentInput) error {
	var docType string
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		admitted, declared, err := admitAttributes(ctx, tx.Attributes(), in.ID, in.Facets)
		if err != nil {
			return err
		}
		documents := tx.Documents()
		if err := requireDemands(ctx, documents, in.ID, append([]string{privilegeUpdate}, declared...)...); err != nil {
			return err
		}
		if docType, err = documents.UpdateDocument(ctx, in.ID, in.Profile, in.UpdatePolicy); err != nil {
			return fmt.Errorf("update document %s: %w", in.ID, err)
		}
		if err := tx.Attributes().WriteAttributes(ctx, in.ID, ActorFrom(ctx).Effective, admitted); err != nil || in.Profile == nil {
			return err
		}
		return EntityChanged(ctx, tx, in.ID)
	})
	if err != nil || docType != "excalidraw" || s.CollabContent == nil {
		return err
	}
	if slices.ContainsFunc(in.Facets, func(input AttributeInput) bool {
		return input.Namespace == "core" && input.Name == "preview_settings"
	}) {
		return s.CollabContent.RefreshPreview(ctx, in.ID)
	}
	return nil
}
