package app

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/gabriel-vasile/mimetype"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// The ingest pipeline is file-service's streaming ingest (internal/domain/service/ingest.go): prefix sniff, optional
// streaming transcode, staged bytes, validation, publication. Its storage and authorization adapters are the canonical ones.
const (
	fileSniffPrefix = 3072
	fileCopyBuffer  = 256 << 10
)

var (
	ErrUploadStalled   = errors.New("upload stalled: no bytes received within the idle timeout")
	ErrImageProcessing = errors.New("image processing failed")
	ErrNoStorageTarget = errors.New("no storage target accepted the blob")
)

// FileUpload carries the verified upload ticket and the file name.
type FileUpload struct {
	UploadClaims
	Name   string
	Format *ArtifactFormat
}

// FileBucketLimits bound an internal ingest, which carries no token: the bucket's own maximum size and allow-list.
type FileBucketLimits struct {
	MaxSize     int64
	AllowedMIME []string
}

type FileBucketReader interface {
	FileBucketLimits(context.Context, uuid.UUID) (FileBucketLimits, error)
}

type UploadedFile struct {
	ID                      uuid.UUID
	Hash                    [32]byte
	Size                    int64
	MIME                    string
	Reused                  bool
	ImageWidth, ImageHeight *int
}

// FilePublication is a staged upload handed to the publication transaction. StagedAt starts the stage's
// publication deadline, the declared file_staging_grace after it (the file ingestion declarations).
type FilePublication struct {
	Upload FileUpload
	Blob   Blob
	// MIME is the stored type; InputMIME the effective input type the allow-lists validate (file-service DetectedMIME).
	MIME        string
	Metadata    json.RawMessage
	StagedAt    time.Time
	AspectRatio *float64
}

// FileBucketPolicy supplies the limits and quota used when writing files in a bucket.
type FileBucketPolicy struct {
	MaxSize     int64
	AllowedMIME []string
	Quota       *int64
	Used        int64
	Allowed     bool
	OwnerBucket bool
}

// Admit is a fresh upload's admission: the operation, the owner's bucket (a grant on one owner never
// charges another bucket), the bucket's size and type limits, then the one Go quota check.
func (p FileBucketPolicy) Admit(size int64, mime string) error {
	switch {
	case !p.Allowed, !p.OwnerBucket:
		return domain.ErrForbidden
	case size > p.MaxSize:
		return ErrFileSize
	case !mimeAllowed(p.AllowedMIME, mime):
		return ErrFileMIME
	}
	return p.AdmitQuota(size)
}

// AdmitQuota is the one Go headroom check. New rows charge their full size and replacement charges only growth.
// A nil quota is unlimited. A zero quota refuses any new row, including an empty file.
func (p FileBucketPolicy) AdmitQuota(size int64) error {
	if p.Quota != nil && (*p.Quota == 0 || p.Used > *p.Quota || size > *p.Quota-p.Used) {
		return ErrFileQuota
	}
	return nil
}

// FilePublisher resolves completed tickets and publishes new files to storage and the ledger.
type FilePublisher interface {
	// ReplayUpload returns an empty result when the ticket has yet to be published.
	ReplayUpload(ctx context.Context, upload FileUpload) (UploadedFile, error)
	PublishFile(ctx context.Context, publication FilePublication, put func(ctx context.Context, target, name string) error) (UploadedFile, error)
}

type FileIngestService struct {
	Publisher FilePublisher
	Buckets   FileBucketReader
	// Contents replaces an existing file's content in place (the WOPI save).
	Contents FileContentRepository
	// Staging is the local volume bytes are staged and hashed on; it never counts as durable.
	Staging BlobStorage
	Targets map[string]BlobStorage
	// Images is nil without the vips build: images then pass through unmeasured.
	Images     ImageProcessor
	Processing FileProcessing
	Metrics    *FileMetrics
}

// Ingest resolves a completed ticket before staging. New bytes are staged, normalized and published under the bound actor.
func (s *FileIngestService) Ingest(ctx context.Context, upload FileUpload, declaredMIME string, body io.Reader) (result UploadedFile, err error) {
	defer func() {
		if upload.Action == UploadReplaceContent {
			s.Metrics.observeReplace(err, false)
		} else if !result.Reused {
			s.Metrics.ObserveIngest(err)
			if err == nil {
				s.Metrics.DocumentOp("create")
			}
		}
	}()
	if upload.FileID == uuid.Nil {
		return UploadedFile{}, domain.ErrInvalid
	}
	if err := ValidateContinuationIdentity(ActingIdentity{Requester: upload.Requester, Effective: upload.Effective}); err != nil {
		return UploadedFile{}, err
	}
	declared := NormalizeMIME(declaredMIME)
	if !mimeAllowed(upload.AllowedMIME, declared) {
		return UploadedFile{}, ErrFileMIME
	}
	ctx = WithActor(ctx, ActorContext{Requester: upload.Requester, Effective: upload.Effective})
	stored, err := s.Publisher.ReplayUpload(ctx, upload)
	if err != nil || stored.Reused {
		return stored, err
	}
	staged, err := s.stage(ctx, &fileLimitReader{reader: body, remaining: upload.MaxSize}, declared)
	if err != nil {
		return UploadedFile{}, err
	}
	defer func() { _ = staged.blob.Discard() }()
	if staged.blob.Size() > upload.MaxSize {
		return UploadedFile{}, ErrFileSize
	}
	if !mimeAllowed(upload.AllowedMIME, staged.detected) {
		return UploadedFile{}, ErrFileMIME
	}
	var aspect *float64
	if upload.Destination != nil {
		aspect, err = upload.Destination.UploadAspect(staged.mime, staged.width, staged.height)
		if err != nil {
			return UploadedFile{}, err
		}
	}
	metadata, err := staged.metadata(upload.Format)
	if err != nil {
		return UploadedFile{}, err
	}
	blob := Blob{Name: staged.blob.Name(), Hash: staged.blob.Hash(), Size: staged.blob.Size()}
	return s.Publisher.PublishFile(ctx, FilePublication{Upload: upload, Blob: blob, MIME: staged.mime,
		Metadata: metadata, StagedAt: staged.blob.CreatedAt(), AspectRatio: aspect}, s.putStaged(staged.blob))
}

// putStaged puts a staged blob on a named target under the blob's persisted name.
func (s *FileIngestService) putStaged(blob StagedBlob) func(ctx context.Context, target, name string) error {
	return func(ctx context.Context, target, name string) error {
		storage, ok := s.Targets[target]
		if !ok {
			return fmt.Errorf("storage target %s unavailable: %w", target, ErrNoStorageTarget)
		}
		return storage.Put(ctx, name, blob)
	}
}

type stagedUpload struct {
	blob StagedBlob
	// mime is the stored type (after a transcode); detected is the effective input type the allow-list validates.
	mime, detected string
	width, height  int
	measured       bool
}

func (u *stagedUpload) metadata(format *ArtifactFormat) (json.RawMessage, error) {
	value := map[string]any{"format": strings.ToLower(u.mime), "format_version": 1}
	if format != nil {
		value["format"], value["format_version"] = format.Format, format.Version
	}
	if u.measured {
		if u.width > 0 && u.height > 0 {
			value["imageWidth"], value["imageHeight"] = u.width, u.height
		} else {
			value["_decodeFailed"] = true
		}
	}
	return json.Marshal(value)
}

func (s *FileIngestService) stage(ctx context.Context, body io.Reader, declared string) (*stagedUpload, error) {
	return s.stageWithImages(ctx, body, declared, true)
}

func (s *FileIngestService) stageWithImages(ctx context.Context, body io.Reader, declared string, normalizeImage bool) (*stagedUpload, error) {
	source := &faultReader{reader: body}
	reader := bufio.NewReaderSize(source, fileSniffPrefix)
	prefix, err := reader.Peek(fileSniffPrefix)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return nil, fmt.Errorf("read upload prefix: %w", err)
	}
	detected := declared
	if len(prefix) > 0 {
		detected = NormalizeMIME(mimetype.Detect(prefix).String())
	}
	blob, err := s.Staging.Stage(ctx)
	if err != nil {
		return nil, fmt.Errorf("open upload stage: %w", err)
	}
	upload := &stagedUpload{blob: blob, mime: detected, detected: detected}
	if err := s.streamInto(ctx, upload, reader, source, len(prefix) > 0, normalizeImage); err != nil {
		_ = blob.Discard()
		return nil, StageCancellationCause(ctx, err)
	}
	if detected == "application/zip" {
		s.recoverOfficeMIME(ctx, upload)
	}
	return upload, nil
}

// streamInto transcodes a normalizable image through the imaging adapter, otherwise copies with a fixed buffer, then measures
// a pass-through image from the completed stage (header-only, the stored bytes unchanged).
func (s *FileIngestService) streamInto(ctx context.Context, upload *stagedUpload, reader io.Reader, source *faultReader, content, normalizeImage bool) error {
	if normalizeImage && content && s.Images != nil && slices.Contains(s.Processing.NormalizeImageMIMEs, upload.detected) {
		input, release, err := s.imageInput(ctx, upload.detected, reader)
		if err != nil {
			return err
		}
		defer release()
		result, err := s.Images.Process(ctx, input, upload.blob, upload.detected)
		switch {
		case source.err != nil:
			return source.err
		case errors.Is(err, ErrImagePixelBudget):
			return err
		case err != nil:
			return fmt.Errorf("%w: %w", ErrImageProcessing, err)
		}
		upload.mime, upload.width, upload.height, upload.measured = NormalizeMIME(result.MIME), result.Width, result.Height, true
		return nil
	}
	if _, err := io.CopyBuffer(upload.blob, reader, make([]byte, fileCopyBuffer)); err != nil {
		return err
	}
	if content && s.Images != nil && strings.HasPrefix(upload.detected, "image/") {
		s.measure(ctx, upload)
	}
	return nil
}

// imageInput stages a HEIC/HEIF upload and decodes it from that stage, because libheif reads to the end and then seeks
// back, which a one-way stream cannot do; every other image streams. release discards the stage.
func (s *FileIngestService) imageInput(ctx context.Context, mime string, reader io.Reader) (io.Reader, func(), error) {
	if mime != "image/heic" && mime != "image/heif" {
		return reader, func() {}, nil
	}
	stage, err := s.Staging.Stage(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("open image input stage: %w", err)
	}
	var staged BlobReader
	if _, err = io.CopyBuffer(stage, reader, make([]byte, fileCopyBuffer)); err == nil {
		staged, err = stage.Open(ctx)
	}
	if err != nil {
		_ = stage.Discard()
		return nil, nil, err
	}
	return staged, func() { _ = staged.Close(); _ = stage.Discard() }, nil
}

// measure is best-effort as in file-service: an unreadable stage leaves the image unmeasured; a decoder verdict is recorded.
func (s *FileIngestService) measure(ctx context.Context, upload *stagedUpload) {
	reader, err := upload.blob.Open(ctx)
	if err != nil {
		return
	}
	defer func() { _ = reader.Close() }()
	source := &faultReader{reader: reader}
	width, height, err := s.Images.MeasureDims(ctx, source, upload.detected)
	if source.err != nil || ctx.Err() != nil {
		return
	}
	upload.measured = true
	if err == nil {
		upload.width, upload.height = width, height
	}
}

// recoverOfficeMIME promotes a zip whose OOXML marker lies past the sniff window to its office type, from the staged central
// directory and the seeded ooxml_directories (file-service recoverOfficeMIME).
func (s *FileIngestService) recoverOfficeMIME(ctx context.Context, upload *stagedUpload) {
	reader, err := upload.blob.Open(ctx)
	if err != nil {
		return
	}
	defer func() { _ = reader.Close() }()
	archive, err := zip.NewReader(reader, upload.blob.Size())
	if err != nil {
		return
	}
	contentTypes, directory := false, ""
	for _, entry := range archive.File {
		if entry.Name == "[Content_Types].xml" {
			contentTypes = true
			continue
		}
		for _, prefix := range s.Processing.OOXMLDirectories {
			if strings.HasPrefix(entry.Name, prefix) {
				directory = prefix
			}
		}
	}
	if !contentTypes || directory == "" {
		return
	}
	for mime, prefix := range s.Processing.OOXMLDirectories {
		if prefix == directory {
			upload.mime, upload.detected = mime, mime
			return
		}
	}
}

func NormalizeMIME(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(strings.SplitN(mime, ";", 2)[0]))
	if mime == "text/rtf" {
		return "application/rtf"
	}
	return mime
}

// mimeAllowed treats an empty allow-list as no type limit, as the bucket's allowed_mime does; an upload token always names one.
func mimeAllowed(allowed []string, mime string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, value := range allowed {
		if NormalizeMIME(value) == mime {
			return true
		}
	}
	return false
}

// fileLimitReader admits one byte past the limit so an exact-limit body still reaches EOF and a larger one is refused.
type fileLimitReader struct {
	reader    io.Reader
	remaining int64
}

func (r *fileLimitReader) Read(p []byte) (int, error) {
	if r.remaining < 0 {
		return 0, ErrFileSize
	}
	if int64(len(p)) > r.remaining+1 {
		p = p[:r.remaining+1]
	}
	n, err := r.reader.Read(p)
	r.remaining -= int64(n)
	if r.remaining < 0 {
		return n, ErrFileSize
	}
	return n, err
}

// faultReader keeps the request stream's own failure, so a size refusal, a stall or a client abort is never reported as
// corrupt image content when the decoder collapses it into a decode error.
type faultReader struct {
	reader io.Reader
	err    error
}

func (r *faultReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && r.err == nil {
		r.err = err
	}
	return n, err
}
