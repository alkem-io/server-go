package app

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// OfficePreviewTarget is the committed source and the automatic preview it may refresh.
type OfficePreviewTarget struct {
	Document, Content, Bucket uuid.UUID
	Preview                   *uuid.UUID
	SourceHash, PreviewHash   [32]byte
	UpdatedAt                 time.Time
	MIME                      string
}

type OfficePreviewRepository interface {
	OfficePreviewTarget(context.Context, uuid.UUID, uuid.UUID) (OfficePreviewTarget, error)
	PublishOfficePreview(context.Context, OfficePreviewTarget, TrustedFileStage, uuid.UUID) error
}

type OfficePreviewService struct {
	Repository OfficePreviewRepository
	Files      *FileDownloadService
	Ingest     *FileIngestService
	System     uuid.UUID
}

// Refresh reads the latest committed Office bytes. Publication compares the source and settings again after rendering.
func (s *OfficePreviewService) Refresh(ctx context.Context, document, file uuid.UUID, onlyMissing bool, render func(context.Context, string, io.Reader) (io.ReadCloser, error)) error {
	target, err := s.Repository.OfficePreviewTarget(ctx, document, file)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if onlyMissing && target.Preview != nil {
		return nil
	}
	input, source, err := s.Files.OpenInternalFile(ctx, target.Content)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	if input.Hash != target.SourceHash {
		return nil
	}
	png, err := render(ctx, target.MIME, source)
	if err != nil {
		return err
	}
	defer func() { _ = png.Close() }()
	limits, err := s.Ingest.Buckets.FileBucketLimits(ctx, target.Bucket)
	if err != nil {
		return err
	}
	staged, err := s.Ingest.StageTrustedFile(ctx, &fileLimitReader{reader: png, remaining: limits.MaxSize}, "image/png", true)
	if err != nil {
		return err
	}
	defer func() { _ = staged.Discard() }()
	if staged.Detected != "image/png" || staged.Blob.Size == 0 {
		return ErrFileMIME
	}
	return s.Repository.PublishOfficePreview(ctx, target, staged, s.System)
}
