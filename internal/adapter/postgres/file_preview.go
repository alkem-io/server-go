package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) MissingOfficePreviews(ctx context.Context) ([]uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]uuid.UUID, error) {
		return bound.q.MissingOfficePreviews(ctx)
	})
}

func (s *Store) OfficePreviewTarget(ctx context.Context, document, file uuid.UUID) (app.OfficePreviewTarget, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.OfficePreviewTarget, error) {
		row, err := bound.q.OfficePreviewTarget(ctx, sqlc.OfficePreviewTargetParams{Document: document, File: file})
		if err != nil {
			return app.OfficePreviewTarget{}, mapErr(err)
		}
		result := app.OfficePreviewTarget{Document: row.ID, Content: row.SourceID, Bucket: row.BucketID,
			Preview: row.PreviewFileID, ContentVersion: row.ContentVersion, MIME: row.Mime}
		copy(result.SourceHash[:], row.SourceHash)
		copy(result.PreviewHash[:], row.PreviewHash)
		return result, nil
	})
}

func (s *Store) PublishOfficePreview(ctx context.Context, preview app.OfficePreviewTarget, stage app.TrustedFileStage, actor uuid.UUID) error {
	target, err := s.prepareAndPut(ctx, stage.Blob, stage.Put)
	if err != nil {
		return err
	}
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		var id uuid.UUID
		if preview.Preview == nil {
			created, err := bound.publishLegacyFile(ctx, LegacyCreateFile{Bucket: preview.Bucket, Creator: &actor, Name: "collabora-preview.png"}, stage, target)
			if err != nil {
				return err
			}
			id = created.ID
		} else {
			id = *preview.Preview
			if err := bound.admitStage(ctx, stage.StagedAt, stage.Blob.Hash[:]); err != nil {
				return err
			}
		}
		matched, err := bound.q.SetOfficePreview(ctx, sqlc.SetOfficePreviewParams{Document: preview.Document, SourceID: preview.Content,
			ContentVersion: preview.ContentVersion, SourceHash: preview.SourceHash[:], OldPreview: preview.Preview, NewPreview: id})
		if err != nil {
			return err
		}
		if matched == 0 {
			return domain.ErrConflict
		}
		if preview.Preview != nil {
			if err := bound.replaceFileContent(ctx, sqlc.ReplaceFileContentParams{File: id, Previous: preview.PreviewHash[:],
				Hash: stage.Blob.Hash[:], Mime: stage.MIME, Size: stage.Blob.Size, Metadata: stage.Metadata, ContentOnly: true}); err != nil {
				return err
			}
			return bound.q.CommitFileBlob(ctx, sqlc.CommitFileBlobParams{Hash: stage.Blob.Hash[:], Target: target})
		}
		return ownFiles(ctx, bound.q, sqlc.ReferenceAdmittedFilesParams{Owner: preview.Document,
			Files: []uuid.UUID{id}})
	})
}
