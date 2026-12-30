package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

type FileRepairCandidate struct {
	ID         uuid.UUID
	Blob       Blob
	MIME, Name string
}

type FileRepairRepository interface {
	FileRepairCandidates(context.Context, uuid.UUID, bool, []string) ([]FileRepairCandidate, error)
	FileRepairSources(context.Context, [32]byte) ([]string, error)
	BackfillFileDimensions(context.Context, uuid.UUID, [32]byte, json.RawMessage) (bool, error)
	RepairFileMIME(context.Context, FileRepairCandidate, string, json.RawMessage) (bool, error)
}

// FileRepairs runs file-service's finite repair passes. The scans and updates are separate from the storage reads.
type FileRepairs struct {
	Repository FileRepairRepository
	Files      *FileDownloadService
	Images     ImageProcessor
	Metrics    *FileMetrics
	Logger     *zap.Logger
}

// RunOfficePreviews repairs missing derivatives once per startup.
func (s *FileRepairs) RunOfficePreviews(ctx context.Context, missing func(context.Context) ([]uuid.UUID, error), refresh func(context.Context, uuid.UUID) error) error {
	documents, err := missing(ctx)
	if err != nil {
		return err
	}
	for _, id := range documents {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := refresh(ctx, id); err != nil && ctx.Err() == nil {
			s.Logger.Warn("repair Office preview", zap.Stringer("document_id", id), zap.Error(err))
		}
	}
	if ctx.Err() == nil {
		s.Logger.Info("Office preview repair completed", zap.Int("candidates", len(documents)))
	}
	return ctx.Err()
}

type repairOutcome int

const (
	repairSkipped repairOutcome = iota
	repairApplied
	repairUndecodable
	repairZeroBytes
	repairNotOffice
	repairReadFailed
)

// Run performs one bounded-keyset scan. Ordinary per-row failures are logged and leave the row retryable.
func (s *FileRepairs) Run(ctx context.Context, dimensions bool) error {
	operation, repair := "mime-repair", s.repairMIME
	if dimensions {
		operation, repair = "dims-backfill", s.repairDimensions
	}
	var totals [6]int
	defer func() {
		if !dimensions {
			s.Metrics.observeMIMERepair(totals)
		}
		s.Logger.Info("file repair results", zap.String("operation", operation),
			zap.Int("changed", totals[repairApplied]), zap.Int("decode_failed", totals[repairUndecodable]),
			zap.Int("skipped", totals[repairSkipped]), zap.Int("zero_bytes", totals[repairZeroBytes]),
			zap.Int("not_office", totals[repairNotOffice]), zap.Int("errors", totals[repairReadFailed]))
	}()

	cursor := uuid.Nil
	generic := slices.Sorted(maps.Keys(genericMIMEs))
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := s.Repository.FileRepairCandidates(ctx, cursor, dimensions, generic)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		for _, file := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			cursor = file.ID
			totals[s.repairOne(ctx, file, repair)]++
		}
	}
}

func (s *FileRepairs) repairOne(ctx context.Context, file FileRepairCandidate,
	repair func(context.Context, FileRepairCandidate) (repairOutcome, error),
) (outcome repairOutcome) {
	defer func() {
		if recovered := recover(); recovered != nil {
			s.Logger.Error("file repair panicked", zap.Stringer("file_id", file.ID), zap.Any("panic", recovered))
			outcome = repairReadFailed
		}
	}()
	outcome, err := repair(ctx, file)
	if err != nil {
		s.Logger.Warn("file repair deferred", zap.Stringer("file_id", file.ID), zap.Error(err))
		return repairReadFailed
	}
	return outcome
}

// The repair recognizes the same six Office zip format extensions as legacy OfficeMIMEForName.
var officeRepairMIMEs = map[string]string{
	".docx": officeBlank["office_text"].mime,
	".xlsx": officeBlank["office_sheet"].mime,
	".pptx": officeBlank["office_slides"].mime,
	".odt":  "application/vnd.oasis.opendocument.text",
	".ods":  "application/vnd.oasis.opendocument.spreadsheet",
	".odp":  "application/vnd.oasis.opendocument.presentation",
}

func (s *FileRepairs) repairMIME(ctx context.Context, file FileRepairCandidate) (repairOutcome, error) {
	mime, ok := officeRepairMIMEs[strings.ToLower(filepath.Ext(file.Name))]
	if !ok {
		return repairSkipped, nil
	}
	prefix, err := s.readMIMEPrefix(ctx, file.Blob)
	if err != nil {
		return repairSkipped, err
	}
	switch {
	case len(prefix) == 0:
		return repairZeroBytes, nil
	case !bytes.HasPrefix(prefix, []byte("PK")):
		return repairNotOffice, nil
	}
	metadata, err := json.Marshal(struct {
		Format string `json:"format"`
	}{mime})
	if err != nil {
		return repairSkipped, err
	}
	applied, err := s.Repository.RepairFileMIME(ctx, file, mime, metadata)
	if applied {
		return repairApplied, err
	}
	return repairSkipped, err
}

// readMIMEPrefix reads at the replica. The startup label check needs only the leading bytes and never populates the
// verified download cache.
func (s *FileRepairs) readMIMEPrefix(ctx context.Context, blob Blob) ([]byte, error) {
	targets, err := s.Repository.FileRepairSources(ctx, blob.Hash)
	if err != nil {
		return nil, err
	}
	var failures []error
	for _, target := range BlobStorages(targets, s.Files.Targets) {
		prefix, err := readRepairPrefix(ctx, target, blob.Name, min(blob.Size, 512))
		if err == nil {
			return prefix, nil
		}
		failures = append(failures, err)
	}
	return nil, errors.Join(append(failures, ErrBlobMissing)...)
}

func readRepairPrefix(ctx context.Context, source BlobStorage, name string, length int64) ([]byte, error) {
	reader, err := source.Open(ctx, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	prefix := make([]byte, length)
	if _, err := io.ReadFull(reader, prefix); err != nil {
		return nil, err
	}
	return prefix, nil
}

func (s *FileRepairs) repairDimensions(ctx context.Context, file FileRepairCandidate) (repairOutcome, error) {
	if s.Images == nil {
		return repairSkipped, nil
	}
	current, reader, err := s.Files.OpenInternalFile(ctx, file.ID, nil)
	if err != nil {
		return repairSkipped, err
	}
	defer func() { _ = reader.Close() }()
	if current.Hash != file.Blob.Hash || current.MIME != file.MIME {
		return repairSkipped, nil
	}
	source := &repairRead{BlobReader: reader}
	width, height, decodeErr := s.Images.MeasureDims(ctx, source, file.MIME)
	if ctx.Err() != nil {
		return repairSkipped, ctx.Err()
	}
	if decodeErr != nil && source.interrupted(current.Size) {
		return repairSkipped, errors.Join(decodeErr, source.failure)
	}
	outcome := repairApplied
	var metadata json.RawMessage
	if decodeErr != nil {
		outcome, metadata = repairUndecodable, json.RawMessage(`{"_decodeFailed":true}`)
	} else {
		if width <= 0 || height <= 0 {
			return repairSkipped, nil
		}
		metadata, err = json.Marshal(struct {
			Width  int `json:"imageWidth"`
			Height int `json:"imageHeight"`
		}{width, height})
		if err != nil {
			return repairSkipped, err
		}
	}
	applied, err := s.Repository.BackfillFileDimensions(ctx, file.ID, file.Blob.Hash, metadata)
	if applied {
		return outcome, err
	}
	return repairSkipped, err
}

// repairRead preserves the seekable handle and captures the faults the decoder wraps as decode errors.
type repairRead struct {
	BlobReader
	bytes   int64
	eof     bool
	failure error
}

func (r *repairRead) Read(p []byte) (int, error) {
	n, err := r.BlobReader.Read(p)
	r.bytes += int64(n)
	switch {
	case errors.Is(err, io.EOF):
		r.eof = true
	case err != nil && r.failure == nil:
		r.failure = err
	}
	return n, err
}

func (r *repairRead) interrupted(size int64) bool {
	return r.failure != nil || r.eof && r.bytes < size
}
