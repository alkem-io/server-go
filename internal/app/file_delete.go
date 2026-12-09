package app

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// DeletableFile is what deleteFile decides from, read in the deletion's transaction: the bound actor's file verdict, whether
// an owner-managed reference holds the file and whether a document or an attestation carries it.
type DeletableFile struct {
	Bucket       uuid.UUID
	Hash         [32]byte
	Deleted      bool
	CanRead      bool
	CanDelete    bool
	OwnerManaged bool
	Carried      bool
}

// FileDeletion is a deleted file and the item its Storage tab listed it under, the owner of its bucket.
type FileDeletion struct {
	File   uuid.UUID
	Parent uuid.UUID
}

type FileDeleteRepository interface {
	// DeleteFile runs decide on the file as read in one transaction and, when decide admits it, detaches its references,
	// deletes the file row in that same transaction.
	DeleteFile(ctx context.Context, file uuid.UUID, decide func(DeletableFile) error) (FileDeletion, error)
	// DeleteTrustedFile runs the same eviction with only the file's deletion state.
	DeleteTrustedFile(ctx context.Context, file uuid.UUID, decide func(DeletableFile) error) (FileDeletion, error)
}

// FileDeleteService is deleteFile: it detaches authorized references and records the
// deletion (legacy document.resolver.mutations.ts deleteDocument checks the document only, never the referencing owners).
type FileDeleteService struct {
	Repository FileDeleteRepository
}

// Delete admits the creator or a FILE_DELETE holder on the bucket's owner (the verdict's upload-metadata answer),
// refuses a file an owner-managed reference holds (a chat attachment: media retirement owns it) and a file
// a document or attestation carries (legacy getUserFacingDocumentOrFail answers not found), and masks a file the caller
// cannot read, or one already deleted, as absent.
func (s *FileDeleteService) Delete(ctx context.Context, file uuid.UUID) (FileDeletion, error) {
	deletion, err := s.Repository.DeleteFile(ctx, file, func(subject DeletableFile) error {
		if !subject.Deleted && !subject.Carried && !subject.CanRead && !subject.CanDelete {
			return domain.ErrNotFound
		}
		if err := businessRefusal(subject); err != nil {
			return err
		}
		if !subject.CanDelete {
			return domain.ErrForbidden
		}
		return nil
	})
	return fileDeletionResult(file, deletion, err)
}

// DeleteForTrustedCaller is the kept internal DELETE /internal/file/{id}: inside the trusted cluster the
// internal caller has authorized already, as legacy's server did before calling file-service's delete,
// so the same eviction runs without an acting identity or a caller-privilege verdict. Every business refusal still applies.
// expected, when given, is the bucket the caller saw; a moved file is a conflict.
func (s *FileDeleteService) DeleteForTrustedCaller(ctx context.Context, file uuid.UUID, expected *uuid.UUID) (FileDeletion, error) {
	deletion, err := s.Repository.DeleteTrustedFile(ctx, file, func(subject DeletableFile) error {
		if err := businessRefusal(subject); err != nil {
			return err
		}
		if expected != nil && subject.Bucket != *expected {
			return domain.ErrConflict
		}
		return nil
	})
	return fileDeletionResult(file, deletion, err)
}

// businessRefusal is what refuses a deletion whoever asks: a deleted file and one a document or attestation carries are absent,
// one an owner-managed reference holds is refused.
func businessRefusal(subject DeletableFile) error {
	switch {
	case subject.Deleted || subject.Carried:
		return domain.ErrNotFound
	case subject.OwnerManaged:
		return domain.ErrForbidden
	}
	return nil
}

// deletable is File.can.delete: deleteFile would admit the caller (one audience with deleteFile).
func deletable(subject DeletableFile) bool {
	return subject.CanDelete && businessRefusal(subject) == nil
}

func fileDeletionResult(file uuid.UUID, deletion FileDeletion, err error) (FileDeletion, error) {
	if err != nil {
		return FileDeletion{}, fmt.Errorf("delete file %s: %w", file, err)
	}
	return deletion, nil
}
