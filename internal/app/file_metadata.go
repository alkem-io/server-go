package app

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// NamedFile is a file's upload name as the kept internal PATCH answers it, with its bucket and image dimensions.
type NamedFile struct {
	ID, Bucket              uuid.UUID
	Name                    string
	Deleted                 bool
	ImageWidth, ImageHeight *int
}

type FileRenameRepository interface {
	// RenameFile reads the file, runs decide on it and, when decide admits a changed name, stores it in the same transaction;
	// it answers the file as it now stands.
	RenameFile(ctx context.Context, file uuid.UUID, name string, decide func(NamedFile) (bool, error)) (NamedFile, error)
}

// FileRenameService is the kept internal PATCH /internal/file/{id} over the canonical file row (legacy file-service
// document_handler.go Update): displayName is the file's upload name, guarded by expectedStorageBucketId; an
// unchanged name writes nothing and answers the current row, as legacy's idempotent no-op did.
type FileRenameService struct {
	Repository FileRenameRepository
	Documents  DocumentRenameRepository
}

type DocumentRenameRepository interface {
	// RenameContentDocument names the one document whose content the file is and the file itself in one transaction; it
	// answers false when the file is not the content of exactly one document.
	RenameContentDocument(ctx context.Context, file uuid.UUID, displayName, fileName string) (bool, error)
}

// RenameContentDocument is legacy's office-document rename from the editor (collaboration-integration.service.ts
// officeDocumentRename, collabora.document.service.ts updateCollaboraDocument): the document's display name, and the file's
// name with the extension of its type; a blank name never renames.
func (s *FileRenameService) RenameContentDocument(ctx context.Context, file uuid.UUID, displayName, extension string) error {
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		return fmt.Errorf("%w: a blank name never renames a document", domain.ErrInvalid)
	}
	fileName := displayName
	if extension != "" {
		fileName += "." + extension
	}
	if err := validateDisplayName(fileName); err != nil {
		return err
	}
	renamed, err := s.Documents.RenameContentDocument(ctx, file, displayName, fileName)
	switch {
	case err != nil:
		return fmt.Errorf("rename document of file %s: %w", file, err)
	case !renamed:
		return fmt.Errorf("file %s is not the content of exactly one document: %w", file, domain.ErrNotFound)
	}
	return nil
}

func (s *FileRenameService) Rename(ctx context.Context, file uuid.UUID, name string, expected *uuid.UUID) (NamedFile, error) {
	if err := validateDisplayName(name); err != nil {
		return NamedFile{}, err
	}
	named, err := s.Repository.RenameFile(ctx, file, name, func(current NamedFile) (bool, error) {
		switch {
		case current.Deleted:
			return false, domain.ErrNotFound
		case expected != nil && current.Bucket != *expected:
			return false, domain.ErrConflict
		}
		return current.Name != name, nil
	})
	if err != nil {
		return NamedFile{}, fmt.Errorf("rename file %s: %w", file, err)
	}
	return named, nil
}

// validateDisplayName is file-service's validateDisplayName (document_handler.go:1187) with its validateStorableText: valid
// UTF-8 without NUL, non-blank, at most 512 bytes, no path separator and no control character.
func validateDisplayName(name string) error {
	switch {
	case !utf8.ValidString(name) || strings.ContainsRune(name, 0):
		return fmt.Errorf("%w: displayName must be valid UTF-8 without NUL", domain.ErrInvalid)
	case strings.TrimSpace(name) == "":
		return fmt.Errorf("%w: displayName must not be empty or whitespace-only", domain.ErrInvalid)
	case len(name) > 512:
		return fmt.Errorf("%w: displayName exceeds maximum length of 512 bytes", domain.ErrInvalid)
	case strings.ContainsAny(name, `/\`):
		return fmt.Errorf("%w: displayName must not contain path separators", domain.ErrInvalid)
	case strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		return fmt.Errorf("%w: displayName must not contain control characters", domain.ErrInvalid)
	}
	return nil
}
