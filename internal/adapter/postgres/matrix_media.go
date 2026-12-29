package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

var errMatrixMediaRetry = errors.New("matrix media send lost a concurrent write")

func (s *Store) MessageMediaLimits(ctx context.Context) (app.FileBucketLimits, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.FileBucketLimits, error) {
		return bound.messageMediaLimits(ctx)
	})
}

func (s *BoundStore) messageMediaLimits(ctx context.Context) (app.FileBucketLimits, error) {
	row, err := s.q.MatrixMessageMediaLimits(ctx)
	if err != nil {
		return app.FileBucketLimits{}, mapErr(err)
	}
	if row.MaxFileSize <= 0 || len(row.AllowedMime) == 0 {
		return app.FileBucketLimits{}, domain.ErrKindUnbound
	}
	return app.FileBucketLimits{MaxSize: row.MaxFileSize, AllowedMIME: row.AllowedMime}, nil
}

func (s *BoundStore) attachMatrixMedia(ctx context.Context, room uuid.UUID, att app.SendMessageAttachment) (app.MessageFileView, error) {
	row, err := s.q.MatrixMediaForSend(ctx, sqlc.MatrixMediaForSendParams{Room: room, Locator: att.LocatorID})
	if errors.Is(err, pgx.ErrNoRows) {
		return app.MessageFileView{}, domain.ErrNotFound
	}
	if err != nil {
		return app.MessageFileView{}, mapErr(err)
	}
	// WebM holds audio or video, and the upload sniffer stores both as video/webm: a browser's voice recording is one.
	webmAudio := att.MediaType == "audio" && row.Mime == "video/webm"
	if att.MediaType != "file" && !webmAudio && !strings.HasPrefix(row.Mime, att.MediaType+"/") ||
		kind.RoomAttachmentMIME[row.RoomKind] != nil && !slices.Contains(kind.RoomAttachmentMIME[row.RoomKind], row.Mime) {
		return app.MessageFileView{}, domain.ErrInvalid
	}
	media := app.MessageFileView{LocatorID: att.LocatorID, FileID: row.ID, MimeType: row.Mime, Size: row.Size, ContentMetadata: row.ContentMetadata}
	if err := s.associateMatrixMedia(ctx, room, &media, att.ContentURI, row.Associated); err != nil {
		return app.MessageFileView{}, err
	}
	return media, nil
}

func (s *BoundStore) associateMatrixMedia(ctx context.Context, room uuid.UUID, media *app.MessageFileView, contentURI func(uuid.UUID) string, associated bool) error {
	sources, err := s.ReadableFileSources(ctx, []uuid.UUID{media.FileID})
	if err != nil {
		return err
	}
	if len(sources) == 0 {
		return domain.ErrNotFound
	}
	author := app.VerdictActor(ctx)
	files, err := s.copyFileUses(ctx, room, sources, &author)
	if err != nil {
		return err
	}
	file := files[0]
	if file == uuid.Nil {
		return domain.ErrNotFound
	}
	if associated {
		if contentURI == nil {
			return domain.ErrInvalid
		}
		if err := s.q.InsertMatrixMediaOccurrence(ctx, sqlc.InsertMatrixMediaOccurrenceParams{Room: room, File: file, Uri: contentURI(file)}); err != nil {
			return err
		}
		media.LocatorID = file
	} else {
		updated, err := s.q.AssociateMatrixMedia(ctx, sqlc.AssociateMatrixMediaParams{Room: room,
			Locator: media.LocatorID, SourceFile: media.FileID, OwnedFile: file,
		})
		if err != nil {
			return err
		}
		if updated == 0 {
			return errMatrixMediaRetry
		}
	}
	if err := ownFiles(ctx, s.q, sqlc.ReferenceAdmittedFilesParams{Owner: room, Files: []uuid.UUID{file}}); err != nil {
		return err
	}
	media.FileID = file
	return nil
}

func (s *BoundStore) retireRedactedMedia(ctx context.Context, room, target uuid.UUID) error {
	removed, err := s.q.ClearRedactedMatrixMedia(ctx, sqlc.ClearRedactedMatrixMediaParams{Room: room, Target: target})
	if err != nil || len(removed) == 0 {
		return err
	}
	locators, files := make([]uuid.UUID, len(removed)), make([]uuid.UUID, len(removed))
	for i, file := range removed {
		locators[i], files[i] = file.LocatorID, file.FileID
	}
	if err := s.q.RetireUnusedMatrixMedia(ctx, sqlc.RetireUnusedMatrixMediaParams{Room: room, Locators: locators}); err != nil {
		return err
	}
	return s.releaseOwnerFiles(ctx, room, files...)
}

func (s *Store) ReadMatrixMedia(ctx context.Context, locator uuid.UUID) (fileverdict.MatrixRead, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (fileverdict.MatrixRead, error) {
		row, err := bound.q.ReadMatrixMediaLocator(ctx, locator)
		if errors.Is(err, pgx.ErrNoRows) {
			return fileverdict.MatrixRead{}, nil
		}
		if err != nil {
			return fileverdict.MatrixRead{}, mapErr(err)
		}
		if !row.CanRead {
			return fileverdict.MatrixRead{}, nil
		}
		return fileverdict.MatrixRead{FileID: row.FileID, CanRead: true}, nil
	})
}

func (s *Store) CompleteMatrixUpload(ctx context.Context, claims app.UploadClaims, file uuid.UUID, uri string) error {
	if claims.FileID != file {
		return domain.ErrNotFound
	}
	return s.inTx(ctx, s.source, func(ctx context.Context, tx *pgscope.View) error {
		bound := s.BindView(tx)
		params := sqlc.StageMatrixMediaLocatorParams{Bucket: claims.Bucket, File: file, Uri: uri}
		if err := bound.q.StageMatrixMediaLocator(ctx, params); err != nil {
			return mapErr(err)
		}
		complete, err := bound.q.MatrixMediaUploadComplete(ctx, sqlc.MatrixMediaUploadCompleteParams{
			Bucket: params.Bucket, File: params.File, Uri: params.Uri,
		})
		if err != nil {
			return mapErr(err)
		}
		if !complete {
			return domain.ErrNotFound
		}
		return nil
	})
}
