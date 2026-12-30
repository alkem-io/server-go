package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/antst/go-yjs/backend"
	"github.com/antst/go-yjs/backend/persistence"
	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/port"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service/whiteboardrender"
)

type previewFilesFixture struct {
	assets map[uuid.UUID]port.PreviewFile
	hashes []string
	levels []string
	blob   []byte
	err    error
}

func (f *previewFilesFixture) LookupPreviewAsset(_ context.Context, id uuid.UUID) (port.PreviewFile, error) {
	if file, ok := f.assets[id]; ok {
		return file, nil
	}
	return port.PreviewFile{}, port.ErrPreviewFileMissing
}

func (f *previewFilesFixture) ReadPreviewAsset(_ context.Context, hash, mime, level string, _ int64) (string, []byte, error) {
	f.hashes, f.levels = append(f.hashes, hash), append(f.levels, level)
	if f.blob != nil || f.err != nil {
		return mime, f.blob, f.err
	}
	return mime, []byte("asset"), nil
}

func savedPreviewImage(t *testing.T) (*ycrdt.Doc, *previewFilesFixture, uuid.UUID, string) {
	t.Helper()
	doc := ycrdt.NewDoc("saved-asset")
	t.Cleanup(doc.Destroy)
	id, bucket := uuid.New(), uuid.New()
	doc.GetMap("files").Set("image-key", id.String())
	e := ycrdt.NewYMap(nil)
	doc.GetMap("elements").Set("image", e)
	for k, v := range map[string]any{
		"id": "image", "index": "a0", "type": "image", "fileId": "image-key",
		"width": 100., "height": 80., "opacity": 100., "scale": ycrdt.ArrayAny{1., 1.},
		"strokeColor": "transparent", "backgroundColor": "transparent",
	} {
		e.Set(k, v)
	}
	pixel := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	pixel.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 255})
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, pixel); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 64)
	fixture := &previewFilesFixture{
		assets: map[uuid.UUID]port.PreviewFile{id: {
			ID: id, BucketID: bucket, ContentHash: hash,
			MIME: "image/png", Size: int64(encoded.Len()),
		}},
		blob: encoded.Bytes(),
	}
	return doc, fixture, bucket, hash
}

func TestSavedImageRendersOnlyFromVerifiedStorageBytes(t *testing.T) {
	doc, fixture, bucket, hash := savedPreviewImage(t)
	source := previewFileSource{files: fixture, bucket: bucket}
	preview, err := whiteboardrender.Render(t.Context(), doc, source.load)
	if err != nil || !slices.Equal(fixture.hashes, []string{hash}) {
		t.Fatalf("verified asset was not read once from storage: %v; reads=%v", err, fixture.hashes)
	}
	img, err := png.Decode(bytes.NewReader(preview))
	if err != nil {
		t.Fatal(err)
	}
	c := img.Bounds().Max.Div(2)
	if got := color.NRGBAModel.Convert(img.At(c.X, c.Y)); got != (color.NRGBA{R: 255, A: 255}) {
		t.Fatalf("stored image did not render at the center: %v", got)
	}
	fixture.blob, fixture.err = nil, errors.New("asset storage unavailable")
	preview, err = whiteboardrender.Render(t.Context(), doc, source.load)
	if !errors.Is(err, fixture.err) || preview != nil {
		t.Fatalf("asset outage returned a partial preview or hid its cause: %v", err)
	}
}

type slowPreviewFiles struct {
	*previewFilesFixture
	preview []byte
}

func (s *slowPreviewFiles) ReadPreviewAsset(ctx context.Context, hash, mime, level string, limit int64) (string, []byte, error) {
	timer := time.NewTimer(7 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return "", nil, ctx.Err()
	case <-timer.C:
		return s.previewFilesFixture.ReadPreviewAsset(ctx, hash, mime, level, limit)
	}
}

func (s *slowPreviewFiles) ReplacePreview(_ context.Context, _ uuid.UUID, _ string, body []byte) error {
	s.preview = body
	return nil
}

func TestWhiteboardPreviewAndSigningWaitForSlowStorage(t *testing.T) {
	for _, mode := range []string{"preview", "signing", "signing with storage timeout"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			doc, fixture, bucket, hash := savedPreviewImage(t)
			update, err := ycrdt.EncodeStateAsUpdateV2(doc, nil)
			if err != nil {
				t.Fatal(err)
			}
			id, previewID := model.DocumentID(uuid.NewString()), uuid.New()
			meta := model.Metadata{ID: id, ContentType: model.ContentTypeWhiteboard, ContentPointer: uuid.NewString(),
				StorageBucketID: bucket, PreviewFileID: &previewID, PreviewMode: "auto"}
			projection := savedProjection{
				metadata: projectionIndex{load: func(context.Context, model.DocumentID) (model.Metadata, error) {
					return meta, nil
				}},
				checkpoints: projectionCheckpoint{load: func(context.Context, backend.DocumentID) (persistence.Checkpoint, error) {
					return persistence.Checkpoint{Encoding: persistence.EncodingV2, Update: update}, nil
				}},
			}
			store := &slowPreviewFiles{previewFilesFixture: fixture}
			if mode == "preview" {
				p := documentPreview{saved: projection, files: store, logger: zap.NewNop()}
				if !p.publish(t.Context(), previewCandidate{id: id, kind: meta.ContentType, live: doc}) {
					t.Fatal("slow image prevented the preview from publishing")
				}
				if _, err := png.DecodeConfig(bytes.NewReader(store.preview)); err != nil {
					t.Fatal(err)
				}
			} else {
				m := Manager{deps: Deps{Metadata: projection.metadata, PreviewCheckpoint: projection.checkpoints,
					PreviewFiles: store}, logger: zap.NewNop()}
				if mode == "signing with storage timeout" {
					fixture.err = context.DeadlineExceeded
					m.deps.PreviewFiles = fixture
					_, err := m.WhiteboardPDF(t.Context(), id)
					if !errors.Is(err, ErrSavedContent) || !errors.Is(err, fixture.err) || errors.Is(err, ErrWhiteboardPDF) {
						t.Fatalf("storage timeout was classified as a rendering refusal: %v", err)
					}
					return
				}
				pdf, err := m.WhiteboardPDF(t.Context(), id)
				if err != nil || !bytes.HasPrefix(pdf, []byte("%PDF-")) {
					t.Fatalf("slow image prevented the signing PDF: %v", err)
				}
			}
			if !slices.Equal(fixture.hashes, []string{hash}) {
				t.Fatalf("wanted one image read, got %d", len(fixture.hashes))
			}
		})
	}
}

func (*previewFilesFixture) ReplacePreview(context.Context, uuid.UUID, string, []byte) error {
	panic("file verification must not write")
}

func (*previewFilesFixture) CreatePreview(context.Context, uuid.UUID, string, []byte) (uuid.UUID, error) {
	panic("file verification must not create")
}

func TestWhiteboardPreviewAssetRequiresTrustedOwnerAndHash(t *testing.T) {
	id, bucket := uuid.New(), uuid.New()
	checkpoint := uuid.New()
	base := port.PreviewFile{ID: id, BucketID: bucket, ContentHash: strings.Repeat("a", 64), MIME: "image/png", Size: 5}
	for _, tc := range []struct {
		name    string
		locator string
		change  func(*port.PreviewFile)
	}{
		{"missing ID", uuid.NewString(), nil},
		{"URL", "https://example.invalid/asset.png", nil},
		{"checkpoint", checkpoint.String(), nil},
		{"wrong owner", id.String(), func(f *port.PreviewFile) { f.BucketID = uuid.New() }},
		{"unpublished", id.String(), func(f *port.PreviewFile) { f.Temporary = true }},
		{"wrong MIME", id.String(), func(f *port.PreviewFile) { f.MIME = "text/html" }},
		{"claims different ID", id.String(), func(f *port.PreviewFile) { f.ID = uuid.New() }},
		{"oversized vector asset", id.String(), func(f *port.PreviewFile) { f.MIME, f.Size = "image/svg+xml", 6000 }},
		{"missing hash", id.String(), func(f *port.PreviewFile) { f.ContentHash = "" }},
		{"trusted", id.String(), nil},
		{"trusted photo larger than the byte bound, read as a size level", id.String(), func(f *port.PreviewFile) { f.Size = 6000 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := base
			if tc.change != nil {
				tc.change(&row)
			}
			files := &previewFilesFixture{assets: map[uuid.UUID]port.PreviewFile{id: row}}
			src := previewFileSource{files: files, bucket: bucket, checkpoint: checkpoint}
			asset, err := src.asset(t.Context(), tc.locator, image.Pt(64, 48), 100)
			if strings.HasPrefix(tc.name, "trusted") {
				if err != nil || asset.mime != "image/png" || string(asset.bytes) != "asset" || !slices.Equal(files.hashes, []string{row.ContentHash}) ||
					!slices.Equal(files.levels, []string{"screen"}) {
					t.Fatalf("trusted asset = %v, %v; reads %v at %v", asset, err, files.hashes, files.levels)
				}
			} else if err == nil || len(files.hashes) != 0 {
				t.Fatalf("unsafe asset validated or triggered a hash read: %v, reads %v", err, files.hashes)
			}
		})
	}
}

func TestPreviewAssetMetadataControlsContentRead(t *testing.T) {
	id, bucket := uuid.New(), uuid.New()
	for _, tc := range []struct {
		stored, expected string
		size             int64
	}{
		{"image/x-png", "image/png", 5},
		{"image/jfif", "image/jpeg", 5},
		{"image/png", "image/png", 4}, // a raster's size level has its own byte size
		{"image/svg+xml", "image/svg+xml", 5},
		{"image/svg+xml", "", 4}, // a vector image is read as stored
		{"image/svg+xml", "", 6},
	} {
		file := port.PreviewFile{
			ID: id, BucketID: bucket,
			ContentHash: strings.Repeat("a", 64), MIME: tc.stored, Size: tc.size,
		}
		fixture := &previewFilesFixture{assets: map[uuid.UUID]port.PreviewFile{id: file}}
		source := previewFileSource{files: fixture, bucket: bucket, checkpoint: uuid.New()}
		got, err := source.asset(t.Context(), id.String(), image.Pt(64, 48), 10)
		if tc.expected == "" {
			if err == nil || len(got.bytes) != 0 {
				t.Fatalf("mismatched size returned image bytes: %v, %v", got, err)
			}
		} else if err != nil || got.mime != tc.expected || string(got.bytes) != "asset" {
			t.Fatalf("registered %q did not produce %q: %v, %v", tc.stored, tc.expected, got, err)
		}
	}
}

// TestLargePhotoRendersFromTheSizeLevelItIsDrawnAt: a 50-megapixel photo stored above the 16 MiB byte bound renders in the
// signing PDF and the preview, read as the smallest cached size level covering the pixels its box is drawn at, never as its
// original: about 1346×1077 on the board-shaped PDF page at 150 DPI, 720×576 on the 1800×720 preview. A small or unmeasured image
// is read at the screen level, which the file service serves as the stored bytes or fits to it (#245).
func TestLargePhotoRendersFromTheSizeLevelItIsDrawnAt(t *testing.T) {
	for _, tc := range []struct {
		name          string
		width, height int
		size          int64
		levels        []string
	}{
		{"large photo in a small box", 8660, 5773, 22 << 20, []string{"screen", "card"}},
		{"small image in a large box", 30, 24, 96, []string{"screen", "screen"}},
		{"unmeasured image", 0, 0, 96, []string{"screen", "screen"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, fixture, bucket, _ := savedPreviewImage(t)
			for id, file := range fixture.assets {
				file.Size, file.ImageWidth, file.ImageHeight = tc.size, tc.width, tc.height
				fixture.assets[id] = file
			}
			source := previewFileSource{files: fixture, bucket: bucket}
			if _, err := whiteboardrender.RenderPDF(t.Context(), doc, source.load); err != nil {
				t.Fatalf("signing PDF refused: %v", err)
			}
			if _, err := whiteboardrender.RenderPreview(t.Context(), doc, nil, source.load, func(err error) {
				t.Errorf("preview omitted the photo: %v", err)
			}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(fixture.levels, tc.levels) {
				t.Fatalf("read at levels %v, want %v", fixture.levels, tc.levels)
			}
		})
	}
}

// TestOriginalAboveTheByteBoundIsAnUnreadableImage: a file service that could not write a level's copy answers the original,
// which can exceed the 16 MiB bound. That image is unreadable: the preview marks it and draws the rest, and signing refuses
// it. A transport failure is not: it fails both renders, to be retried (#245).
func TestOriginalAboveTheByteBoundIsAnUnreadableImage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		unreadable bool
	}{
		{"original above the bound", fmt.Errorf("read: %w", port.ErrPreviewFileTooLarge), true},
		{"transport failure", errors.New("connection reset by peer"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, fixture, bucket, _ := savedPreviewImage(t)
			for id, file := range fixture.assets {
				file.Size, file.ImageWidth, file.ImageHeight = 22<<20, 8660, 5773
				fixture.assets[id] = file
			}
			fixture.err = tc.err
			source := previewFileSource{files: fixture, bucket: bucket}
			if _, err := whiteboardrender.RenderPDF(t.Context(), doc, source.load); err == nil || errors.Is(err, whiteboardrender.ErrInvalidScene) != tc.unreadable {
				t.Fatalf("signing PDF answered %v, unreadable image %v", err, tc.unreadable)
			}
			marked := 0
			_, err := whiteboardrender.RenderPreview(t.Context(), doc, nil, source.load, func(error) { marked++ })
			if (err == nil) != tc.unreadable || marked != map[bool]int{true: 1}[tc.unreadable] {
				t.Fatalf("preview answered %v with %d marked images, unreadable image %v", err, marked, tc.unreadable)
			}
		})
	}
}

// TestVectorAboveTheRasterizersPixelLimitRendersInPreviewAndPDF: a 6000×4000 vector, 24 megapixels at its own size and so above
// the rasterizer's 16,777,216-pixel limit there, is rasterised within the screen box and renders in the signing PDF and the
// preview instead of being marked unreadable (#245).
func TestVectorAboveTheRasterizersPixelLimitRendersInPreviewAndPDF(t *testing.T) {
	doc, fixture, bucket, _ := savedPreviewImage(t)
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="6000" height="4000"><rect width="100%" height="100%" fill="#0000ff"/></svg>`)
	for id, file := range fixture.assets {
		file.MIME, file.Size = "image/svg+xml", int64(len(svg))
		fixture.assets[id] = file
	}
	fixture.blob = svg
	source := previewFileSource{files: fixture, bucket: bucket}
	if _, err := whiteboardrender.RenderPDF(t.Context(), doc, source.load); err != nil {
		t.Fatalf("signing PDF refused the vector: %v", err)
	}
	if _, err := whiteboardrender.RenderPreview(t.Context(), doc, nil, source.load, func(err error) {
		t.Errorf("preview marked the vector unreadable: %v", err)
	}); err != nil {
		t.Fatal(err)
	}
}
