package postgres

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type documentWrites struct{ *transaction }

func (t *transaction) Documents() app.DocumentWriteRepository { return documentWrites{t} }

func (r documentWrites) UpdateDocument(ctx context.Context, id uuid.UUID, profile *app.ProfilePatch, policy *string) error {
	params := sqlc.UpdateDocumentParams{ID: id, Policy: policy}
	if profile != nil {
		description, err := r.ownProfileDescription(ctx, id, profile.Description)
		if err != nil {
			return err
		}
		params.DisplayName, params.Tagline, params.Description = profile.DisplayName, profile.Tagline, description
		params.Location = profile.Location
	}
	found, err := r.q.UpdateDocument(ctx, params)
	if err != nil {
		return mapErr(err)
	}
	if found == 0 {
		return domain.ErrNotFound
	}
	if policy != nil {
		r.recordAccessChange(accessSubtree, id)
	}
	return nil
}

func (r documentWrites) DeleteDocuments(ctx context.Context, ids []uuid.UUID, mode app.DocumentRemoval) ([]uuid.UUID, error) {
	params := sqlc.DeleteDocumentRowParams{ExpiredOnly: mode == app.SweepDraft, Superseded: mode == app.SupersedeTemplateDocument}
	if params.ExpiredOnly {
		params.DraftTtl = r.draftTTL()
	}
	keys := sqlc.DocumentFileIDsParams{Ids: ids, Contents: make([]uuid.UUID, len(ids)), Previews: make([]uuid.UUID, len(ids))}
	parents := make([]uuid.UUID, len(ids))
	for i, id := range ids {
		// The attestations first, then the entity: the order the attempt's end takes them in.
		copies, err := r.q.DeleteDocumentAttestations(ctx, id)
		if err != nil {
			return nil, mapErr(err)
		}
		// Tombstone before deleting the row so the specialization guard leaves the identity in place.
		parents[i], err = r.q.TombstoneDocument(ctx, id)
		if err != nil {
			return nil, documentRemovalError(err, params.ExpiredOnly)
		}
		params.ID = id
		removed, err := r.q.DeleteDocumentRow(ctx, params)
		if err != nil {
			return nil, documentRemovalError(err, params.ExpiredOnly)
		}
		if !removed.Removed {
			return nil, fmt.Errorf("%w: %w", domain.ErrConflict, app.ErrDocumentLocked)
		}
		keys.Contents[i], keys.Previews[i] = *cmp.Or(removed.ContentFileID, &uuid.Nil), *cmp.Or(removed.PreviewFileID, &uuid.Nil)
		keys.SignedCopies = append(keys.SignedCopies, copies...)
	}
	if err := r.q.ClearDocumentContent(ctx, ids); err != nil {
		return nil, mapErr(err)
	}
	files, err := r.q.DocumentFileIDs(ctx, keys)
	if err != nil {
		return nil, mapErr(err)
	}
	var owned, previews []uuid.UUID
	for _, file := range files {
		if file.PreviewOnly {
			previews = append(previews, file.ID)
		} else {
			owned = append(owned, file.ID)
		}
	}
	if _, err := r.q.DetachFileReferences(ctx, sqlc.DetachFileReferencesParams{Ids: owned, RuntimeOnlyIds: previews}); err != nil {
		return nil, mapErr(err)
	}
	if err := r.q.DeleteDocumentFiles(ctx, sqlc.DeleteDocumentFilesParams{Ids: ids, Files: append(owned, previews...)}); err != nil {
		return nil, mapErr(err)
	}
	r.recordAccessChange(accessSubtree, ids...)
	return parents, nil
}

func documentRemovalError(err error, expiredOnly bool) error {
	if expiredOnly && errors.Is(err, pgx.ErrNoRows) {
		return app.ErrDraftNotExpired
	}
	return mapErr(err)
}

func (r documentWrites) ClearCollaborationPreview(ctx context.Context, id uuid.UUID) error {
	return mapErr(r.q.ClearCollaborationPreview(ctx, id))
}

func (r documentWrites) RenewDraft(ctx context.Context, id uuid.UUID) error {
	return mapErr(r.q.RenewDocumentDraft(ctx, sqlc.RenewDocumentDraftParams{ID: id, DraftTtl: r.draftTTL()}))
}

func (r documentWrites) CreateDocument(ctx context.Context, document app.NewDocument) (uuid.UUID, error) {
	params := sqlc.CreateDocumentParams{Parent: document.Parent, Handle: document.Handle, Name: document.Name, ID: document.ID,
		Author: document.Author, DocType: sqlc.AuthzEntityKind(document.DocType), Role: document.Role, Settings: document.Settings}
	if document.Draft {
		params.DraftTtl = r.draftTTL()
	}
	id, err := r.q.CreateDocument(ctx, params)
	if err != nil {
		return id, mapErr(err)
	}
	return id, r.referenceCreatedFiles(ctx, id, string(document.Settings))
}

func (r documentWrites) ExpiredDrafts(ctx context.Context) ([]uuid.UUID, error) {
	ids, err := r.q.ExpiredDrafts(ctx, r.draftTTL())
	return ids, mapErr(err)
}

func (s *Store) draftTTL() pgtype.Interval {
	return pgtype.Interval{Microseconds: int64(s.deployment.Shared.DocumentDraftTTL / time.Microsecond), Valid: true}
}

func (s *Store) DocumentUploadTarget(ctx context.Context, document uuid.UUID, mime string) (app.DocumentUploadTarget, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.DocumentUploadTarget, error) {
		return bound.DocumentUploadTarget(ctx, document, mime)
	})
}

func (s *BoundStore) DocumentUploadTarget(ctx context.Context, document uuid.UUID, mime string) (app.DocumentUploadTarget, error) {
	row, err := s.q.DocumentUploadTarget(ctx, sqlc.DocumentUploadTargetParams{ID: document, NewMime: mime})
	target := app.DocumentUploadTarget{Engine: row.Engine, DocType: string(row.DocType), NewName: row.NewName, DisplayName: row.DisplayName,
		Locked: row.Locked, Size: row.Size, MIME: row.Mime, MaxSize: row.MaxSize}
	if row.ContentFileID != nil {
		target.File = *row.ContentFileID
	}
	if row.BucketID != nil {
		target.Bucket = *row.BucketID
	}
	copy(target.Previous[:], row.Previous)
	return target, mapErr(err)
}

// AttachContent creates a new document's content file in its own bucket, on the same blob.
func (r documentWrites) AttachContent(ctx context.Context, id, file, author uuid.UUID, assets map[uuid.UUID]uuid.UUID, pins map[uuid.UUID]app.FilePin) (app.DocumentContentFile, error) {
	sources := make([]uuid.UUID, 1, len(assets)+1)
	sources[0] = file
	var reserved []map[uuid.UUID]uuid.UUID
	if len(assets) > 0 {
		for source := range assets {
			sources = append(sources, source)
		}
		reserved = append(reserved, assets)
	}
	copies, err := r.copyPinnedFiles(ctx, id, sources, &author, pins, reserved...)
	if err != nil {
		return app.DocumentContentFile{}, err
	}
	copied, ok := copies[file]
	if !ok {
		return app.DocumentContentFile{}, fmt.Errorf("content file %s: %w", file, domain.ErrNotFound)
	}
	if len(assets) > 0 {
		if err := r.attachCopiedAssets(ctx, id, assets, copies); err != nil {
			return app.DocumentContentFile{}, err
		}
	}
	row, err := r.q.AttachDocumentContent(ctx, sqlc.AttachDocumentContentParams{ID: id, File: copied})
	return app.DocumentContentFile{ID: row.ID, Hash: row.ContentHash, MIME: row.Mime, Size: row.Size, Metadata: row.ContentMetadata}, mapErr(err)
}

func (r documentWrites) attachCopiedAssets(ctx context.Context, id uuid.UUID, assets, copies map[uuid.UUID]uuid.UUID) error {
	files := make([]uuid.UUID, 0, len(assets))
	for source, target := range assets {
		if copies[source] != target {
			return fmt.Errorf("document asset %s: %w", source, domain.ErrNotFound)
		}
		files = append(files, target)
	}
	return ownFiles(ctx, r.q, sqlc.ReferenceAdmittedFilesParams{
		Owner: id, Files: files, SameBucketOnly: true,
	})
}

func (r documentWrites) WhiteboardImportAssets(ctx context.Context, board uuid.UUID, sources []uuid.UUID) (app.WhiteboardImportDestination, error) {
	rows, err := r.q.WhiteboardImportAssets(ctx, sqlc.WhiteboardImportAssetsParams{Board: board, Sources: sources})
	if err != nil || len(rows) == 0 {
		return app.WhiteboardImportDestination{}, mapErr(err)
	}
	destination := app.WhiteboardImportDestination{
		Bucket: rows[0].Bucket, Limits: app.FileBucketLimits{MaxSize: rows[0].MaxFileSize, AllowedMIME: rows[0].AllowedMime},
		Sources: make(map[uuid.UUID]app.WhiteboardImportSource, len(rows)),
	}
	for _, row := range rows {
		if row.FileID != uuid.Nil {
			destination.Sources[row.FileID] = app.WhiteboardImportSource{MIME: row.Mime, Size: row.Size, AlreadyOwned: row.AlreadyOwned}
		}
	}
	return destination, nil
}

func (r documentWrites) AttachWhiteboardImportAssets(ctx context.Context, board uuid.UUID, sources, staged []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	files := slices.Clone(staged)
	copies := make(map[uuid.UUID]uuid.UUID, len(sources))
	if len(sources) != 0 {
		creator := app.AttributedActor(ctx)
		var err error
		copies, err = r.copyFiles(ctx, board, sources, &creator)
		if err != nil {
			return nil, err
		}
		for _, source := range sources {
			file, found := copies[source]
			if !found {
				return nil, domain.ErrNotFound
			}
			files = append(files, file)
		}
	}
	return copies, ownFiles(ctx, r.q, sqlc.ReferenceAdmittedFilesParams{Owner: board, Files: files})
}
