//go:build vips

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mgilbir/pdf0"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/imaging"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

func memoTestImaging(t *testing.T) memoImaging {
	t.Helper()
	processor, err := imaging.New(t.Context(), zap.NewNop(), config.FileImaging{PixelBudget: 100_000_000})
	require.NoError(t, err)
	return processor // the vips build's imaging adapter normalises memo images
}

func memoTestFiles(files map[uuid.UUID][]byte) func(context.Context, uuid.UUID) (app.FileDownload, app.BlobReader, error) {
	return func(_ context.Context, id uuid.UUID) (app.FileDownload, app.BlobReader, error) {
		return app.FileDownload{Hash: sha256.Sum256(files[id]), Size: int64(len(files[id]))}, struct {
			*bytes.Reader
			io.Closer
		}{bytes.NewReader(files[id]), io.NopCloser(nil)}, nil
	}
}

// TestMemoImageTurnsUprightByItsEXIF: an imported JPEG keeps its EXIF orientation, which legacy's sharp().rotate() applied before
// fitting it (memo.pdf.image.resolver.ts:61-72); the imaging adapter's one libvips chain does it here.
func TestMemoImageTurnsUprightByItsEXIF(t *testing.T) {
	stored := image.NewRGBA(image.Rect(0, 0, 80, 40)) // red left, blue right, as stored
	for x := range 80 {
		for y := range 40 {
			stored.Set(x, y, map[bool]color.RGBA{true: {255, 0, 0, 255}, false: {0, 0, 255, 255}}[x < 40])
		}
	}
	var plain bytes.Buffer
	require.NoError(t, jpeg.Encode(&plain, stored, &jpeg.Options{Quality: 95}))
	const exif = "Exif\x00\x00II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00\x00\x00\x00\x00" // Orientation 6
	rotated := append(append([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0, byte(len(exif) + 2)}, exif...), plain.Bytes()[2:]...)
	id, size := uuid.New(), 0
	upright, err := memoImage(t.Context(), memoTestFiles(map[uuid.UUID][]byte{id: rotated}), memoTestImaging(t), id, &size)
	require.NoError(t, err)
	shown, err := jpeg.Decode(bytes.NewReader(upright))
	require.NoError(t, err)
	require.Equal(t, image.Rect(0, 0, 40, 80), shown.Bounds(), "turned a quarter clockwise: portrait")
	top, bottom := color.RGBAModel.Convert(shown.At(20, 10)).(color.RGBA), color.RGBAModel.Convert(shown.At(20, 70)).(color.RGBA)
	require.True(t, top.R > 200 && top.B < 60, "the red left edge is now the top: %v", top)
	require.True(t, bottom.B > 200 && bottom.R < 60, "the blue right edge is now the bottom: %v", bottom)
}

// TestMemoPDFEmbedsItsOwnImagesThroughLibvips: the memo's own SVG, named by legacy's uploader URL, and its transparent PNG embed
// through the one libvips chain; an external image whose URL does not parse stays legacy's labelled link.
func TestMemoPDFEmbedsItsOwnImagesThroughLibvips(t *testing.T) {
	vector, glass := uuid.New(), uuid.New()
	var transparent bytes.Buffer
	require.NoError(t, png.Encode(&transparent, image.NewNRGBA(image.Rect(0, 0, 30, 30))))
	files := map[uuid.UUID][]byte{
		vector: []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="120" height="60"><rect width="120" height="60" fill="#00aa00"/></svg>`),
		glass:  transparent.Bytes(),
	}
	const origin = "https://memo.example.test"
	html := `<p>pictures <img alt="vector" src="` + origin + `/api/private/rest/storage/document/` + vector.String() + `">` +
		`<img alt="clear" src="/api/files/` + glass.String() + `"><img alt="broken" src="https://example.org/%zz.png"></p>`
	page, images, err := memoPage(t.Context(), []byte(html), []uuid.UUID{vector, glass}, memoTestFiles(files), memoTestImaging(t), origin)
	require.NoError(t, err)
	require.Len(t, images, 2)
	pdf, err := memoPDF(t.Context(), page, images)
	require.NoError(t, err)
	printed, err := pdf0.Read(bytes.NewReader(pdf), int64(len(pdf)))
	require.NoError(t, err)
	embedded, err := printed.ExtractImagesContext(t.Context())
	require.NoError(t, err)
	require.Len(t, embedded, 2, "the SVG and the transparent PNG, both the memo's own")
	text := strings.Join(pdftotextPages(t, pdf, printed.PageCount()), "")
	require.Equal(t, 1, strings.Count(text, "Image: broken"), "an unparsable external URL is a label, never a failure")
}
