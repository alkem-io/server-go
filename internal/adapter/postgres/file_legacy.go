package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// LegacyFile is the file-service internal record over canonical file storage.
type LegacyFile struct {
	ID, Bucket uuid.UUID
	Creator    *uuid.UUID
	Hash       [32]byte
	Size       int64
	Name, MIME string
	CreatedAt  time.Time
	Temporary  bool
	Metadata   json.RawMessage
}

func legacyFileOf(row sqlc.File) LegacyFile {
	file := LegacyFile{ID: row.ID, Bucket: row.BucketID, Creator: row.CreatedBy, Size: row.Size, Name: row.Name, MIME: row.Mime,
		CreatedAt: row.CreatedAt, Temporary: row.AttachmentState == "never", Metadata: row.ContentMetadata}
	copy(file.Hash[:], row.ContentHash)
	return file
}

func (s *Store) LegacyFileByID(ctx context.Context, id uuid.UUID) (LegacyFile, error) {
	row, err := unboundQueries(s.source).LegacyFileByID(ctx, id)
	return legacyFileOf(row), mapErr(err)
}

func (s *Store) LegacyBlobByHash(ctx context.Context, hash [32]byte) (app.FileDownload, error) {
	q := unboundQueries(s.source)
	row, err := q.LegacyBlobByHash(ctx, hash[:])
	if err != nil {
		return app.FileDownload{}, mapErr(err)
	}
	targets, err := q.BlobReadTargets(ctx, hash[:])
	return app.FileDownload{BlobName: row.Name, Hash: hash, Size: row.Size, Targets: targets}, mapErr(err)
}

// LegacyCreateFile carries the trusted create fields left in the canonical file model.
type LegacyCreateFile struct {
	ID        *uuid.UUID // preassigned when a row names the file before it exists
	Bucket    uuid.UUID
	Creator   *uuid.UUID
	Name      string
	Temporary bool
}

func (s *Store) CreateLegacyFile(ctx context.Context, in LegacyCreateFile, stage app.TrustedFileStage) (LegacyFile, error) {
	target, err := s.prepareAndPut(ctx, stage.Blob, stage.Put)
	if err != nil {
		return LegacyFile{}, err
	}
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (LegacyFile, error) {
		return bound.publishLegacyFile(ctx, in, stage, target)
	})
}

func (s *BoundStore) publishLegacyFile(ctx context.Context, in LegacyCreateFile, stage app.TrustedFileStage, target string) (LegacyFile, error) {
	if err := s.admitStage(ctx, stage.StagedAt, stage.Blob.Hash[:]); err != nil {
		return LegacyFile{}, err
	}
	if err := s.admitBucketQuota(ctx, in.Bucket, stage.Blob.Size); err != nil {
		return LegacyFile{}, err
	}
	hash := stage.Blob.Hash[:]
	if err := s.q.CommitFileBlob(ctx, sqlc.CommitFileBlobParams{Hash: hash, Target: target}); err != nil {
		return LegacyFile{}, err
	}
	state := "attached"
	if in.Temporary {
		state = "never"
	}
	row, err := s.q.InsertLegacyFile(ctx, sqlc.InsertLegacyFileParams{ID: in.ID, Bucket: in.Bucket, Creator: in.Creator, Name: in.Name,
		State: state, Hash: hash, Mime: stage.MIME, Size: stage.Blob.Size, Metadata: stage.Metadata})
	return legacyFileOf(row), err
}

// LegacyCopyFile carries the imported internal copy contract without retired policy fields.
type LegacyCopyFile struct {
	Source, Bucket uuid.UUID
	Creator        *uuid.UUID
	Name           *string
}

func (s *Store) CopyLegacyFile(ctx context.Context, in LegacyCopyFile) (LegacyFile, error) {
	var result LegacyFile
	err := s.source.PlatformWrite(ctx, s.transactionBound, func(ctx context.Context, view *pgscope.View) error {
		bound := s.BindView(view)
		if _, err := bound.q.LegacyFileByID(ctx, in.Source); err != nil {
			return err
		}
		copies, err := bound.copyFileRows(ctx, sqlc.CopyFilesParams{DirectBucket: &in.Bucket, Creator: in.Creator,
			OverrideName: in.Name, Sources: []uuid.UUID{in.Source}})
		if err != nil {
			return err
		}
		if len(copies) == 0 {
			return fmt.Errorf("destinationBucketId: %w", domain.ErrInvalid)
		}
		row, err := bound.q.LegacyFileByID(ctx, copies[0].Copy)
		result = legacyFileOf(row)
		return err
	})
	return result, mapErr(err)
}

// LegacyFilePatch applies the file-service re-home fields after the caller has authorized the operation.
type LegacyFilePatch struct {
	File                      uuid.UUID
	Expected, Bucket, Creator *uuid.UUID
	SetCreator                bool
	Name, State               *string
}

func (s *Store) PatchLegacyFile(ctx context.Context, in LegacyFilePatch) (LegacyFile, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (LegacyFile, error) {
		row, err := bound.q.PatchLegacyFile(ctx, sqlc.PatchLegacyFileParams{ID: in.File, Expected: in.Expected, Bucket: in.Bucket,
			Creator: in.Creator, SetCreator: in.SetCreator, Name: in.Name, State: in.State})
		if !errors.Is(err, pgx.ErrNoRows) {
			return legacyFileOf(row), err
		}
		current, err := bound.q.LegacyFileByID(ctx, in.File)
		if err != nil {
			return LegacyFile{}, err
		}
		if in.Expected != nil && current.BucketID != *in.Expected {
			return LegacyFile{}, domain.ErrConflict
		}
		if in.State != nil && *in.State == "never" && current.AttachmentState != "never" {
			return LegacyFile{}, fmt.Errorf("temporaryLocation cannot erase the first attachment: %w", domain.ErrInvalid)
		}
		if in.Bucket != nil && *in.Bucket != current.BucketID {
			return LegacyFile{}, fmt.Errorf("storageBucketId would leave a reference outside its owner bucket (AKF01): %w", domain.ErrInvalid)
		}
		return LegacyFile{}, domain.ErrConflict
	})
}

func (s *Store) BackfillFileDimensions(ctx context.Context, id uuid.UUID, hash [32]byte, dimensions json.RawMessage) (bool, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		count, err := bound.q.BackfillFileDimensions(ctx, sqlc.BackfillFileDimensionsParams{ID: id, Hash: hash[:], Dimensions: dimensions})
		return count > 0, err
	})
}
