package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

func checkUploadBinding(ctx context.Context, upload app.FileUpload) error {
	actor := app.ActorFrom(ctx)
	if upload.Effective != actor.Effective || upload.Requester != actor.Requester {
		return domain.ErrForbidden
	}
	if upload.FileID == uuid.Nil || upload.Owner == uuid.Nil || upload.Bucket == uuid.Nil || upload.Attributed == uuid.Nil {
		return domain.ErrInvalid
	}
	return nil
}

// ReplayUpload returns the existing file for a create or staging grant without reading the request body.
func (s *Store) ReplayUpload(ctx context.Context, upload app.FileUpload) (app.UploadedFile, error) {
	if err := checkUploadBinding(ctx, upload); err != nil {
		return app.UploadedFile{}, err
	}
	if upload.Action == app.UploadReplaceContent {
		return app.UploadedFile{}, nil
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.UploadedFile, error) {
		file, err := bound.publishedUpload(ctx, upload)
		if errors.Is(err, pgx.ErrNoRows) {
			return app.UploadedFile{}, nil
		}
		return file, err
	})
}

// PublishFile accepts the first durable put and commits the file row, blob and accepting replica together.
func (s *Store) PublishFile(ctx context.Context, publication app.FilePublication, put func(ctx context.Context, target, name string) error) (app.UploadedFile, error) {
	if err := checkUploadBinding(ctx, publication.Upload); err != nil {
		return app.UploadedFile{}, err
	}
	target, err := s.prepareAndPut(ctx, publication.Blob, put)
	if err != nil {
		return app.UploadedFile{}, err
	}
	result, err := writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.UploadedFile, error) {
		if err := bound.admitStage(ctx, publication.StagedAt, publication.Blob.Hash[:]); err != nil {
			return app.UploadedFile{}, err
		}
		switch publication.Upload.Action {
		case app.UploadCreateAndAttach, app.UploadStageMedia:
			return bound.insertUploadedFile(ctx, publication, target)
		case app.UploadReplaceContent:
			return bound.replaceGrantedUpload(ctx, publication, target)
		default:
			return app.UploadedFile{}, domain.ErrInvalid
		}
	})
	return result, mapErr(err)
}

// ReplaceFileContent is the imported store-and-link on the same protocol: the new blob is prepared and put as an upload's,
// then the replace commits the blob and re-points the file when it still holds the content the caller read (a changed or
// deleted file answers ErrConflict, as the imported compare-and-set did).
func (s *Store) ReplaceFileContent(ctx context.Context, replacement app.FileReplacement, put func(ctx context.Context, target, name string) error) (app.UploadedFile, error) {
	target, err := s.prepareAndPut(ctx, replacement.Blob, put)
	if err != nil {
		return app.UploadedFile{}, err
	}
	hash := replacement.Blob.Hash
	result, err := writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.UploadedFile, error) {
		if err := bound.admitStage(ctx, replacement.StagedAt, hash[:]); err != nil {
			return app.UploadedFile{}, err
		}
		if err := bound.q.CommitFileBlob(ctx, sqlc.CommitFileBlobParams{Hash: hash[:], Target: target}); err != nil {
			return app.UploadedFile{}, err
		}
		current, err := bound.q.ReplaceableFile(ctx, replacement.File)
		if errors.Is(err, pgx.ErrNoRows) {
			return app.UploadedFile{}, fmt.Errorf("file %s was deleted during the replace: %w", replacement.File, domain.ErrConflict)
		}
		if err != nil {
			return app.UploadedFile{}, err
		}
		metadata, err := replacementMetadata(current.ContentMetadata, replacement.Metadata)
		if err != nil {
			return app.UploadedFile{}, err
		}
		if err := bound.replaceFileContent(ctx, sqlc.ReplaceFileContentParams{Saver: replacement.Saver, Hash: hash[:], Mime: replacement.MIME,
			Size: replacement.Blob.Size, Metadata: metadata, File: replacement.File, Previous: replacement.Previous[:], ContentOnly: replacement.ContentOnly}); err != nil {
			return app.UploadedFile{}, err
		}
		docs, err := bound.q.SearchFileDocuments(ctx, replacement.File)
		if err != nil {
			return app.UploadedFile{}, err
		}
		if len(docs) != 0 {
			if err := app.EntityChanged(ctx, &transaction{BoundStore: bound}, docs[0], docs[1:]...); err != nil {
				return app.UploadedFile{}, err
			}
		}
		return app.UploadedFile{ID: replacement.File, Hash: hash, Size: replacement.Blob.Size, MIME: replacement.MIME}, nil
	})
	return result, mapErr(err)
}

// replaceFileContent admits growth in the current bucket and then uses the same compare-and-set for every writer.
func (s *BoundStore) replaceFileContent(ctx context.Context, replacement sqlc.ReplaceFileContentParams) error {
	quota, err := s.q.FileReplacementQuota(ctx, sqlc.FileReplacementQuotaParams{File: replacement.File, Size: replacement.Size, Previous: replacement.Previous})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("file %s changed or was deleted during the replace: %w", replacement.File, domain.ErrConflict)
	}
	if err != nil {
		return mapErr(err)
	}
	if growth := replacement.Size - quota.Size; growth > 0 {
		if err := (app.FileBucketPolicy{Quota: quota.QuotaBytes, Used: quota.UsedBytes}).AdmitQuota(growth); err != nil {
			return err
		}
	}
	replacement.Bucket = quota.BucketID
	if !replacement.ContentOnly && replacement.Saver != nil {
		replacement.DraftTtl = s.draftTTL()
	}
	replaced, err := s.q.ReplaceFileContent(ctx, replacement)
	if err == nil {
		switch {
		case replaced.Replaced == 0:
			return fmt.Errorf("file %s changed or was deleted during the replace: %w", replacement.File, domain.ErrConflict)
		case replaced.MissingDraftTtl:
			return app.ErrInvalidDraftTTL
		}
	}
	return mapErr(err)
}

func (s *BoundStore) admitBucketQuota(ctx context.Context, bucket uuid.UUID, size int64) error {
	quota, err := s.q.FileBucketQuota(ctx, bucket)
	if err != nil {
		return err
	}
	return (app.FileBucketPolicy{Quota: quota.QuotaBytes, Used: quota.UsedBytes}).AdmitQuota(size)
}

// replacementMetadata keeps the stored artifact format for WOPI and raw file writes.
func replacementMetadata(current, extracted []byte) ([]byte, error) {
	var prior, next map[string]json.RawMessage
	if err := json.Unmarshal(current, &prior); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(extracted, &next); err != nil {
		return nil, err
	}
	if next == nil {
		return nil, fmt.Errorf("replacement metadata must be a JSON object: %w", domain.ErrInvalid)
	}
	for _, key := range []string{"format", "format_version"} {
		if value, ok := prior[key]; ok {
			next[key] = value
		} else {
			delete(next, key)
		}
	}
	return json.Marshal(next)
}

// ReplaceableFile reads a content replace's subject.
func (s *Store) ReplaceableFile(ctx context.Context, file uuid.UUID) (app.ReplaceableFile, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.ReplaceableFile, error) {
		row, err := bound.q.ReplaceableFile(ctx, file)
		if err != nil {
			return app.ReplaceableFile{}, mapErr(err)
		}
		current := app.ReplaceableFile{MIME: row.Mime, MaxSize: row.MaxFileSize}
		copy(current.Hash[:], row.ContentHash)
		return current, nil
	})
}

// prepareAndPut commits the blob and a pending ledger row per enabled target, then puts the bytes on the first target in read
// order that accepts them, recording each attempt before its put.
func (s *Store) prepareAndPut(ctx context.Context, blob app.Blob, put func(ctx context.Context, target, name string) error) (string, error) {
	hash := blob.Hash
	prepared, err := writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (sqlc.PrepareFileBlobRow, error) {
		return bound.q.PrepareFileBlob(ctx, sqlc.PrepareFileBlobParams{Hash: hash[:], Name: blob.Name, Size: blob.Size})
	})
	if err != nil {
		return "", mapErr(err)
	}
	target, err := putOnFirstTarget(ctx, prepared.Targets, func(ctx context.Context, target string) error {
		// The attempt is committed before the put begins.
		// An upload puts its bytes whatever the row's state; the attempt counts only on a row still due.
		if err := writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
			_, err := bound.q.StartBlobReplicaPut(ctx, sqlc.StartBlobReplicaPutParams{Hash: hash[:], Target: target})
			return err
		}); err != nil {
			return err
		}
		return put(ctx, target, prepared.Name)
	})
	return target, mapErr(err)
}

func putOnFirstTarget(ctx context.Context, targets []string, put func(context.Context, string) error) (string, error) {
	failures := make([]error, 0, len(targets))
	for _, target := range targets {
		err := put(ctx, target)
		if err == nil {
			return target, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		failures = append(failures, fmt.Errorf("storage target %s: %w", target, err))
	}
	return "", errors.Join(append(failures, app.ErrNoStorageTarget)...)
}

func (s *BoundStore) insertUploadedFile(ctx context.Context, publication app.FilePublication, target string) (app.UploadedFile, error) {
	upload, hash := publication.Upload, publication.Blob.Hash
	quota, err := s.q.FileUploadQuota(ctx, sqlc.FileUploadQuotaParams{Owner: upload.Owner, Bucket: upload.Bucket})
	if err != nil {
		return app.UploadedFile{}, err
	}
	if err := (app.FileBucketPolicy{Quota: quota.QuotaBytes, Used: quota.UsedBytes}).AdmitQuota(publication.Blob.Size); err != nil {
		// A concurrent request may have finished since the initial lookup and now counts toward quota.
		stored, lookupErr := s.publishedUpload(ctx, upload)
		if errors.Is(lookupErr, pgx.ErrNoRows) {
			return app.UploadedFile{}, err
		}
		return stored, lookupErr
	}
	id, err := s.q.InsertUploadedFile(ctx, sqlc.InsertUploadedFileParams{File: upload.FileID, Bucket: upload.Bucket, Hash: hash[:],
		Mime: publication.MIME, Size: publication.Blob.Size, Name: upload.Name, Metadata: publication.Metadata, CreatedBy: upload.Attributed})
	if errors.Is(err, pgx.ErrNoRows) {
		return s.publishedUpload(ctx, upload)
	}
	if err != nil {
		return app.UploadedFile{}, err
	}
	if err := s.q.CommitFileBlob(ctx, sqlc.CommitFileBlobParams{Hash: hash[:], Target: target}); err != nil {
		return app.UploadedFile{}, err
	}
	if upload.Action == app.UploadCreateAndAttach {
		if err := s.attachGrantedUpload(ctx, upload, publication.AspectRatio, publication.MIME); err != nil {
			return app.UploadedFile{}, err
		}
	}
	return app.UploadedFile{ID: id, Hash: hash, Size: publication.Blob.Size, MIME: publication.MIME}, nil
}

func (s *BoundStore) replaceGrantedUpload(ctx context.Context, publication app.FilePublication, target string) (app.UploadedFile, error) {
	upload, blob := publication.Upload, publication.Blob
	current, err := s.DocumentUploadTarget(ctx, upload.Owner, publication.MIME)
	if err != nil {
		return app.UploadedFile{}, err
	}
	if err := current.Admit(publication.MIME, blob.Size); err != nil {
		return app.UploadedFile{}, err
	}
	if current.File != upload.FileID || current.Bucket != upload.Bucket {
		return app.UploadedFile{}, domain.ErrNotFound
	}
	rename := upload.DisplayName != nil && *upload.DisplayName != current.DisplayName
	file := app.UploadedFile{ID: upload.FileID, Hash: blob.Hash, Size: blob.Size, MIME: publication.MIME,
		Reused: current.Previous == blob.Hash && current.MIME == publication.MIME && !rename}
	if file.Reused {
		return file, nil
	}
	if err := s.q.CommitFileBlob(ctx, sqlc.CommitFileBlobParams{Hash: blob.Hash[:], Target: target}); err != nil {
		return app.UploadedFile{}, err
	}
	var name *string
	if current.NewName != "" {
		name = &current.NewName
	}
	if err := s.replaceFileContent(ctx, sqlc.ReplaceFileContentParams{File: upload.FileID, Hash: blob.Hash[:], Size: blob.Size,
		Mime: publication.MIME, Name: name, Metadata: publication.Metadata, Previous: current.Previous[:],
		Saver: &upload.Effective, UnlockedDocument: &upload.Owner}); err != nil {
		return app.UploadedFile{}, err
	}
	events := []kind.OutboxEvent{app.ContributionFact(ctx, kind.OfficeReplaced, upload.Owner, ""), app.EntityChangedEvent(upload.Owner, nil, nil)}
	if rename {
		if _, err := s.q.UpdateDocument(ctx, sqlc.UpdateDocumentParams{ID: upload.Owner, DisplayName: upload.DisplayName}); err != nil {
			return app.UploadedFile{}, err
		}
	}
	tx := transaction{BoundStore: s}
	return file, tx.Enqueue(ctx, events)
}

// admitStage refuses an expired stage; an admitted one keeps its uncommitted blob from the aborted-upload removal
// until this transaction ends.
func (s *BoundStore) admitStage(ctx context.Context, stagedAt time.Time, hash []byte) error {
	expired, err := s.q.AdmitFileStage(ctx, sqlc.AdmitFileStageParams{StagedAt: stagedAt, Hash: hash})
	if err != nil {
		return err
	}
	if expired {
		return app.ErrStageDeadline
	}
	return nil
}

// FileBucketLimits reads the bucket's own limits for an internal ingest.
func (s *Store) FileBucketLimits(ctx context.Context, bucket uuid.UUID) (app.FileBucketLimits, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.FileBucketLimits, error) {
		row, err := bound.q.FileBucketLimits(ctx, bucket)
		if err != nil {
			return app.FileBucketLimits{}, mapErr(err)
		}
		return app.FileBucketLimits{MaxSize: row.MaxFileSize, AllowedMIME: row.AllowedMime}, nil
	})
}

func (s *BoundStore) publishedUpload(ctx context.Context, upload app.FileUpload) (app.UploadedFile, error) {
	row, err := s.q.PublishedUpload(ctx, sqlc.PublishedUploadParams{File: upload.FileID, Owner: upload.Owner, Bucket: upload.Bucket, CreatedBy: upload.Attributed})
	if err != nil {
		return app.UploadedFile{}, err
	}
	result := app.UploadedFile{ID: row.ID, Size: row.Size, MIME: row.Mime, Reused: true}
	copy(result.Hash[:], row.ContentHash)
	return result, nil
}
