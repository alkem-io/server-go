package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
)

// ErrContentEmpty refuses replacing a file's content with nothing (the imported EMPTY_CONTENT rejection).
var ErrContentEmpty = errors.New("empty content")

// FileMIMEMismatch preserves the MIME pair returned by legacy store-and-link.
type FileMIMEMismatch struct{ Known, Detected string }

func (e *FileMIMEMismatch) Error() string {
	return fmt.Sprintf("content type %q does not match the document's stored type %q", e.Detected, e.Known)
}
func (e *FileMIMEMismatch) Unwrap() error { return ErrFileMIME }

// ReplaceableFile is what a content replace reads first: the stored type, the current content and the bucket's size limit.
type ReplaceableFile struct {
	MIME    string
	Hash    [32]byte
	MaxSize int64
}

// FileReplacement re-points File from the content Previous to Blob; Saver is the actor the save is made for, which renews a
// draft only when it is the document's creator.
type FileReplacement struct {
	File     uuid.UUID
	Saver    *uuid.UUID
	Previous [32]byte
	Blob     Blob
	MIME     string
	Metadata json.RawMessage
	StagedAt time.Time
	// ContentOnly leaves document version and draft metadata to the caller of the trusted bytes API.
	ContentOnly bool
}

type FileContentRepository interface {
	ReplaceableFile(ctx context.Context, file uuid.UUID) (ReplaceableFile, error)
	ReplaceFileContent(ctx context.Context, replacement FileReplacement, put func(ctx context.Context, target, name string) error) (UploadedFile, error)
}

// genericMIMEs are the detections that never contradict a stored type (the imported model.IsGenericMIME set).
var genericMIMEs = map[string]bool{"application/zip": true, "application/octet-stream": true, "text/plain": true}

// ReplaceContent replaces a WOPI file's bytes in place within its bucket's size limit.
func (s *FileIngestService) ReplaceContent(ctx context.Context, file uuid.UUID, saver *uuid.UUID, body io.Reader) (UploadedFile, error) {
	return s.replaceContent(ctx, file, saver, body, true)
}

// ReplaceTrustedContent is file-service's store-and-link. Its HTTP body reader enforces the configured upload size limit.
func (s *FileIngestService) ReplaceTrustedContent(ctx context.Context, file uuid.UUID, body io.Reader) (UploadedFile, error) {
	return s.replaceContent(ctx, file, nil, body, false)
}

func (s *FileIngestService) replaceContent(ctx context.Context, file uuid.UUID, saver *uuid.UUID, body io.Reader, useBucketLimit bool) (result UploadedFile, err error) {
	var keptKnownMIME bool
	defer func() { s.Metrics.observeReplace(err, keptKnownMIME) }()
	current, err := s.Contents.ReplaceableFile(ctx, file)
	if err != nil {
		return UploadedFile{}, err
	}
	if useBucketLimit {
		body = &fileLimitReader{reader: body, remaining: current.MaxSize}
	}
	staged, err := s.stage(ctx, body, NormalizeMIME(current.MIME))
	if err != nil {
		return UploadedFile{}, err
	}
	defer func() { _ = staged.blob.Discard() }()
	switch {
	case staged.blob.Size() == 0:
		return UploadedFile{}, ErrContentEmpty
	case useBucketLimit && staged.blob.Size() > current.MaxSize:
		return UploadedFile{}, ErrFileSize
	}
	mime, err := replacementMIME(NormalizeMIME(current.MIME), staged)
	if err != nil {
		return UploadedFile{}, err
	}
	keptKnownMIME = genericMIMEs[staged.detected] && mime != staged.mime
	metadata, err := staged.metadata(nil)
	if err != nil {
		return UploadedFile{}, err
	}
	blob := Blob{Name: staged.blob.Name(), Hash: staged.blob.Hash(), Size: staged.blob.Size()}
	fileResult, err := s.Contents.ReplaceFileContent(ctx, FileReplacement{File: file, Saver: saver, Previous: current.Hash, Blob: blob, MIME: mime,
		Metadata: metadata, StagedAt: staged.blob.CreatedAt(), ContentOnly: !useBucketLimit}, s.putStaged(staged.blob))
	if err == nil && staged.width > 0 && staged.height > 0 {
		fileResult.ImageWidth, fileResult.ImageHeight = &staged.width, &staged.height
	}
	return fileResult, err
}

// replacementMIME keeps the stored type authoritative (the imported reconcileReplaceMIME): a generic stored type takes the
// detection, a generic detection keeps the stored type, and a different specific detection is refused.
func replacementMIME(known string, staged *stagedUpload) (string, error) {
	switch {
	case known == "" || genericMIMEs[known]:
		return staged.mime, nil
	case genericMIMEs[staged.detected]:
		return known, nil
	case staged.detected == known:
		return staged.mime, nil
	default:
		return "", &FileMIMEMismatch{Known: known, Detected: staged.detected}
	}
}
