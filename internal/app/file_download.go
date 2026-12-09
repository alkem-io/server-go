package app

import (
	"context"
	"errors"
	"io"
	"math"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/domain"
)

type FileDownload struct {
	BlobName        string
	Targets         []string
	Hash            [32]byte
	Size            int64
	MIME            string
	SizeLevel       string
	Name            string
	OriginalName    string
	Extension       string
	DetectExtension bool
}

type FileDownloadRepository interface {
	DownloadFile(context.Context, uuid.UUID, FileAccessRequest, *[32]byte) (FileDownload, error)
	// MediaReference is the file and room of the mxc locator whose media id is ref, up to two of them.
	MediaReference(ctx context.Context, ref string) ([]MediaReference, error)
}

// MediaReference is a room's mxc locator: the room that holds the message and the file it names.
type MediaReference struct {
	Room, File uuid.UUID
}

// ImageLevel is a downscale level: a pixel budget, or else a bounding box.
type ImageLevel struct{ Pixels, Width, Height int }

var imageLevels = map[string]ImageLevel{"small": {Pixels: 104960}, "card": {Pixels: 562500}, "screen": {Width: 2560, Height: 1440}}

func ImageSizeLevel(name string) (ImageLevel, bool) {
	level, ok := imageLevels[name]
	return level, ok
}

type FileDownloadService struct {
	Verdicts   *fileverdict.CoreVerdictClient
	Repository FileDownloadRepository
	Cache      FileByteCache
	Targets    map[string]BlobStorage
	Variant    func(ctx context.Context, level, mime string, blob Blob, sources []BlobStorage) (BlobReader, bool, error)
	Metrics    *FileMetrics
	// System is the file container's service actor, under which it reads its own ledger.
	System uuid.UUID
}

// ResolveMediaReference is the kept legacy by-reference lookup: the one room and file whose mxc locator
// carries the media id; none is absent and two are the named ambiguity (no room holds a media id twice: acceptance and the
// anonymised production copy both count 0).
func (s *FileDownloadService) ResolveMediaReference(ctx context.Context, ref string) (MediaReference, error) {
	found, err := s.Repository.MediaReference(WithActor(ctx, ActorContext{Requester: s.System, Effective: s.System}), ref)
	switch {
	case err != nil:
		return MediaReference{}, err
	case len(found) == 0:
		return MediaReference{}, domain.ErrNotFound
	case len(found) > 1:
		return MediaReference{}, ErrFileOccurrenceAmbiguous
	}
	return found[0], nil
}

// Open is the one post-verdict read of a granted file: its download description, the occurrence's name included, and its
// verified bytes through the cache. An exact revalidation returns the current description without looking up replicas or
// opening a reader.
func (s *FileDownloadService) Open(ctx context.Context, grant fileverdict.FileReadGrant, imageOnly bool, level string, revalidation ...*[32]byte) (FileDownload, BlobReader, error) {
	if grant.FileID() == uuid.Nil || grant.Kind() == "" {
		return FileDownload{}, nil, fileverdict.ErrDenied
	}
	occurrence := FileAccessRequest{}
	if owner, slot, selected := grant.Occurrence(); selected {
		occurrence.Owner, occurrence.Slot = &owner, &slot
	}
	var cachedHash *[32]byte
	if len(revalidation) != 0 {
		cachedHash = revalidation[0]
	}
	file, err := s.Repository.DownloadFile(ctx, grant.FileID(), occurrence, cachedHash)
	if err != nil {
		return FileDownload{}, nil, err
	}
	if imageOnly && !strings.HasPrefix(file.MIME, "image/") {
		return FileDownload{}, nil, fileverdict.ErrDenied
	}
	if cachedHash != nil && file.Hash == *cachedHash {
		return file, nil, nil
	}
	if level != "" && s.Variant != nil {
		mime := NormalizeMIME(file.MIME)
		if strings.HasPrefix(mime, "image/") && !strings.HasPrefix(mime, "image/svg") {
			reader, scaled, err := s.Variant(ctx, level, mime, Blob{Name: file.BlobName, Hash: file.Hash, Size: file.Size}, BlobStorages(file.Targets, s.Targets))
			if scaled {
				file.SizeLevel = level
				file.MIME = variantMIME(mime, file.MIME)
			}
			return file, reader, err
		}
	}
	reader, err := s.read(ctx, file)
	return file, reader, err
}

func variantMIME(source, stored string) string {
	if source == "image/bmp" {
		return "image/jpeg"
	}
	return stored
}

func (s *FileDownloadService) read(ctx context.Context, file FileDownload) (BlobReader, error) {
	return s.Cache.Open(ctx, Blob{Name: file.BlobName, Hash: file.Hash, Size: file.Size}, BlobStorages(file.Targets, s.Targets))
}

// ErrBatchContentLimit is an item the aggregate response budget no longer fits; the caller retries it in a smaller batch.
var ErrBatchContentLimit = errors.New("batch content limit exceeded")

// BatchContent is one requested id's outcome in the content batch.
type BatchContent struct {
	Found   bool
	Content []byte
	MIME    string
	Err     error
}

// ReadContentBatch is the kept internal content batch (legacy file-service FileService.ReadContentBatch):
// each id's verified bytes in request order, duplicates included, with no verdict, for internal callers only;
// a missing row or blob, a failed read and the aggregate budget are per-item outcomes, never the batch's.
func (s *FileDownloadService) ReadContentBatch(ctx context.Context, ids []uuid.UUID, budget int64) []BatchContent {
	results := make([]BatchContent, 0, len(ids))
	for _, id := range ids {
		file, reader, err := s.readContent(ctx, id, budget)
		if err != nil {
			results = append(results, BatchContent{Err: err})
			continue
		}
		content, err := io.ReadAll(reader)
		if err = errors.Join(err, reader.Close()); err != nil {
			results = append(results, BatchContent{Err: err})
			continue
		}
		budget -= int64(len(content))
		results = append(results, BatchContent{Found: true, Content: content, MIME: file.MIME})
	}
	return results
}

// OpenInternalFile opens verified bytes for the trusted file-service content route.
func (s *FileDownloadService) OpenInternalFile(ctx context.Context, id uuid.UUID) (FileDownload, BlobReader, error) {
	return s.readContent(ctx, id, math.MaxInt64)
}

// OpenInternalBlob opens an immutable blob selected by the trusted file-service hash route.
func (s *FileDownloadService) OpenInternalBlob(ctx context.Context, file FileDownload) (BlobReader, error) {
	return s.read(ctx, file)
}

func (s *FileDownloadService) readContent(ctx context.Context, id uuid.UUID, remaining int64) (FileDownload, BlobReader, error) {
	file, err := s.Repository.DownloadFile(ctx, id, FileAccessRequest{}, nil)
	if err != nil {
		return FileDownload{}, nil, err
	}
	if remaining <= 0 || file.Size > remaining {
		return FileDownload{}, nil, ErrBatchContentLimit
	}
	reader, err := s.read(ctx, file)
	return file, reader, err
}
