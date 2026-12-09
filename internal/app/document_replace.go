package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// ErrDocumentLocked refuses content replacement or deletion while an existing WOPI lock is active.
var ErrDocumentLocked = errors.New("document is being edited")

// DocumentUploadTarget holds the state needed to grant or execute an Office content replacement.
type DocumentUploadTarget struct {
	File, Bucket                                uuid.UUID
	Previous                                    [32]byte
	MIME, Engine, DocType, NewName, DisplayName string
	Size, MaxSize                               int64
	Locked                                      bool
}

func (r DocumentUploadTarget) Admit(mime string, size int64) error {
	switch {
	case r.Engine != engineWOPI:
		return &ValidationError{Message: "owner: only an Office document's content can be replaced", Cause: domain.ErrInvalid}
	case r.Locked:
		return &ValidationError{Message: "This document is currently being edited. Please try again once no one is editing.", Cause: ErrDocumentLocked}
	case r.File == uuid.Nil:
		return fmt.Errorf("document has no backing file: %w", domain.ErrNotFound)
	case size == 0:
		return &ValidationError{Message: "file: the replacement must have content", Cause: ErrContentEmpty}
	case size > r.MaxSize:
		return &ValidationError{Message: "file: the replacement exceeds the bucket size limit", Cause: ErrFileSize}
	case officeTypeByMIME[mime] != r.DocType:
		return &ValidationError{Message: "file: the replacement must be the same kind of document", Cause: domain.ErrInvalid}
	}
	return nil
}

// Replace is the source-document path. Office uploads use a replace-content grant.
func (s *DocumentService) Replace(ctx context.Context, id, source uuid.UUID) error {
	if source == uuid.Nil {
		return domain.ErrInvalid
	}
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		documents := tx.Documents()
		if err := requireDemands(ctx, documents, id, privilegeUpdate); err != nil {
			return err
		}
		subject, err := documents.DocumentUploadTarget(ctx, id, "")
		if err != nil {
			return fmt.Errorf("replace document %s: %w", id, err)
		}
		if subject.Engine == engineWOPI {
			return &ValidationError{Message: "An Office replacement requires a REPLACE_CONTENT upload grant.", Cause: domain.ErrInvalid}
		}
		return fmt.Errorf("replacing from a source document needs the live collaboration room: %w", domain.ErrUnavailable)
	})
}
