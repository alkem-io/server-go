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
	// Width and Height are the image's recorded upright size, 0 when it was not measured.
	Width, Height int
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

// imageLevels are the cached downscale levels, smallest first.
var imageLevels = []struct {
	name string
	ImageLevel
}{{"small", ImageLevel{Pixels: 104960}}, {"card", ImageLevel{Pixels: 562500}}, {"screen", ImageLevel{Width: 2560, Height: 1440}}}

func ImageSizeLevel(name string) (ImageLevel, bool) {
	for _, level := range imageLevels {
		if level.name == name {
			return level.ImageLevel, true
		}
	}
	return ImageLevel{}, false
}

// Fit is the size of the level's copy of a width × height image, and whether it is smaller than the image: a box scales by
// min(1, X/w, Y/h), a budget by the square root of budget / (w × h).
func (l ImageLevel) Fit(width, height int) (int, int, bool) {
	if l.Pixels == 0 {
		switch {
		case width <= l.Width && height <= l.Height:
			return width, height, false
		case width*l.Height >= height*l.Width:
			return l.Width, max(1, (height*l.Width+width/2)/width), true
		}
		return max(1, (width*l.Height+height/2)/height), l.Height, true
	}
	scale := math.Sqrt(float64(l.Pixels) / (float64(width) * float64(height)))
	if scale >= 1 {
		return width, height, false
	}
	return min(l.Pixels, max(1, int(float64(width)*scale))), min(l.Pixels, max(1, int(float64(height)*scale))), true
}

// CoveringImageLevel is the smallest level whose copy of a width × height image has at least needWidth × needHeight pixels, or ""
// for the original: when no level covers the need, or when the image already fits the smallest level that would. An image of
// unknown size (0) is read at the largest level, which the file service fits to it as it reads it.
func CoveringImageLevel(width, height, needWidth, needHeight int) string {
	if width <= 0 || height <= 0 {
		return imageLevels[len(imageLevels)-1].name
	}
	for _, level := range imageLevels {
		w, h, scaled := level.Fit(width, height)
		if !scaled {
			return ""
		}
		if w >= needWidth && h >= needHeight {
			return level.name
		}
	}
	return ""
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
	return s.openLevel(ctx, file, level)
}

// openLevel opens a raster image's cached copy at level, or the original bytes for no level or any other file.
func (s *FileDownloadService) openLevel(ctx context.Context, file FileDownload, level string) (FileDownload, BlobReader, error) {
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

// OpenInternalImage opens an internal image at the smallest cached level that covers the pixels need asks for its recorded size,
// or its original bytes when none does (a renderer's read of an embedded image, #245).
func (s *FileDownloadService) OpenInternalImage(ctx context.Context, id uuid.UUID, need func(width, height int) (int, int)) (FileDownload, BlobReader, error) {
	return s.readContent(ctx, id, math.MaxInt64, need)
}

// variantMIME is the type a level's copy is served as: its source's, except BMP's, written as JPEG, and AVIF's, written as WebP.
func variantMIME(source, stored string) string {
	switch source {
	case "image/bmp":
		return "image/jpeg"
	case "image/avif":
		return "image/webp"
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
		file, reader, err := s.readContent(ctx, id, budget, nil)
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
	return s.readContent(ctx, id, math.MaxInt64, nil)
}

// OpenInternalBlob opens an immutable blob selected by the trusted file-service hash route, as its cached copy at level when the
// caller names the level and a raster image MIME (file.MIME).
func (s *FileDownloadService) OpenInternalBlob(ctx context.Context, file FileDownload, level string) (FileDownload, BlobReader, error) {
	return s.openLevel(ctx, file, level)
}

// readContent is the trusted internal read of a file's bytes; need, when given, selects the cached size level covering it.
func (s *FileDownloadService) readContent(ctx context.Context, id uuid.UUID, remaining int64, need func(width, height int) (int, int)) (FileDownload, BlobReader, error) {
	file, err := s.Repository.DownloadFile(ctx, id, FileAccessRequest{}, nil)
	if err != nil {
		return FileDownload{}, nil, err
	}
	if remaining <= 0 || file.Size > remaining {
		return FileDownload{}, nil, ErrBatchContentLimit
	}
	level := ""
	if need != nil {
		width, height := need(file.Width, file.Height)
		level = CoveringImageLevel(file.Width, file.Height, width, height)
	}
	return s.openLevel(ctx, file, level)
}
