package postgres

import (
	"context"

	"github.com/google/uuid"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// DeleteFile is deleteFile's one transaction: read the subject, decide, and delete the file. The blob stays.
func (s *Store) DeleteFile(ctx context.Context, file uuid.UUID, decide func(app.DeletableFile) error) (app.FileDeletion, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.FileDeletion, error) {
		row, err := bound.q.DeletableFile(ctx, file)
		return evictFile(ctx, bound.q, file, deletableFile(row), err, decide)
	})
}

// DeleteTrustedFile uses the direct deletion-state read for authorized internal callers.
func (s *Store) DeleteTrustedFile(ctx context.Context, file uuid.UUID, decide func(app.DeletableFile) error) (app.FileDeletion, error) {
	var deletion app.FileDeletion
	err := s.source.WithTrustedFileDeletion(ctx, func(ctx context.Context, queries pgscope.TrustedFileDeletionQueries) error {
		row, readErr := queries.TrustedDeletableFile(ctx, file)
		subject := app.DeletableFile{Bucket: row.BucketID, Deleted: row.AttachmentState == "deleted", OwnerManaged: row.OwnerManaged, Carried: row.Carried}
		var err error
		deletion, err = evictFile(ctx, queries, file, subject, readErr, decide)
		return err
	})
	return deletion, mapErr(err)
}

func evictFile(ctx context.Context, queries interface {
	DetachFileReferences(context.Context, sqlc.DetachFileReferencesParams) ([]uuid.UUID, error)
	MarkRoomChanges(context.Context, []uuid.UUID) error
	DeleteFileRows(context.Context, []uuid.UUID) (int64, error)
}, file uuid.UUID, subject app.DeletableFile, err error, decide func(app.DeletableFile) error) (app.FileDeletion, error) {
	if err == nil {
		err = decide(subject)
	}
	var avatarOwners []uuid.UUID
	if err == nil {
		avatarOwners, err = queries.DetachFileReferences(ctx, sqlc.DetachFileReferencesParams{Ids: []uuid.UUID{file}})
	}
	if err == nil && len(avatarOwners) > 0 {
		err = queries.MarkRoomChanges(ctx, avatarOwners) // the Matrix avatar went with the file: its rooms show it no more (#481)
	}
	if err == nil {
		_, err = queries.DeleteFileRows(ctx, []uuid.UUID{file})
	}
	if err != nil {
		return app.FileDeletion{}, err
	}
	return app.FileDeletion{File: file, Parent: subject.Bucket}, nil
}

// RetireUnreferencedItemFiles retires a closing document's unused assets in the caller's transaction.
func (s *BoundStore) RetireUnreferencedItemFiles(ctx context.Context, item uuid.UUID, keep []uuid.UUID) error {
	files, err := s.q.ReleaseUnkeptDocumentFileRefs(ctx, sqlc.ReleaseUnkeptDocumentFileRefsParams{Item: item, Keep: keep})
	if err != nil || len(files) == 0 {
		return mapErr(err)
	}
	// Evict runtime references only. RESTRICT protects any live owner that attaches before deletion.
	_, err = s.q.DetachFileReferences(ctx, sqlc.DetachFileReferencesParams{RuntimeOnlyIds: files})
	if err == nil {
		_, err = s.q.DeleteFileRows(ctx, files)
	}
	return mapErr(err)
}

func deletableFile(row sqlc.DeletableFileRow) app.DeletableFile {
	subject := app.DeletableFile{Bucket: row.BucketID, Deleted: row.AttachmentState == "deleted", CanRead: row.CanRead,
		CanDelete: row.CanDelete, OwnerManaged: row.OwnerManaged, Carried: row.Carried}
	copy(subject.Hash[:], row.ContentHash)
	return subject
}
