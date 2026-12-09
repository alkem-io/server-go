package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mgilbir/pdf0"
	"github.com/mgilbir/pdf0/htmlpdf"
	"github.com/mgilbir/pdf0/object"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// TestMemoPartsReadOnlyPdf0sShape: the partition reads the stream shape pdf0 v0.9.1's htmlpdf writes and refuses anything else, so a
// changed shape fails the memo's PDF rather than mis-cutting it.
func TestMemoPartsReadOnlyPdf0sShape(t *testing.T) {
	heads, parts, err := memoGroups([]byte(`q 0.75 0 0 -0.75 40 800 cm
q 0 0 0 rg 0 10 100 12 re f Q
q /Span <</ActualText (x)>> BDC BT /F1 13.33 Tf 1 0 0 -1 0 40 Tm [(a) 2 (b)] TJ ET EMC Q
q 30 0 0 20 0 60 cm /Im1 Do Q
Q`))
	require.NoError(t, err)
	require.Equal(t, []string{"q 0.75 0 0 -0.75 40 800 cm"}, heads, "the block's q and its cm")
	require.Len(t, parts, 3)
	require.Equal(t, []bool{true, true, true}, []bool{parts[0].solid, parts[1].solid, parts[2].solid})
	require.InDelta(t, memoSheetH-(800-0.75*10), parts[0].top, 0.01, "a rect's top, from the sheet's top")
	for name, shape := range map[string]string{
		"a path":              `q 1 0 0 1 0 0 cm q 0 0 m 1 1 l S Q Q`,
		"an operator outside": `0 0 1 1 re f`,
		"a block without cm":  `q q 0 0 1 1 re f Q Q`,
		"a nested group":      `q 1 0 0 1 0 0 cm q q 0 0 1 1 re f Q Q Q`,
		"an inline image":     `q 1 0 0 1 0 0 cm q BI /W 1 ID x EI Q Q`,
	} {
		_, _, err := memoGroups([]byte(shape))
		require.ErrorIs(t, err, errMemoShape, name)
	}
}

// fakeImaging stands in for libvips: the image's size from its header, and the chain's output or failure.
type fakeImaging struct {
	width, height, out int
	err                error
}

func (f fakeImaging) MeasureDims(context.Context, io.Reader, string) (int, int, error) {
	return f.width, f.height, nil
}
func (f fakeImaging) FlattenedJPEG(context.Context, []byte, int, int) ([]byte, error) {
	return make([]byte, f.out), f.err
}

// TestMemoImagesKeepLegacysLimits: legacy's 16,777,216 source pixels from the header and its 16 MiB summed over the normalised JPEGs
// (memo.pdf.image.resolver.ts:56-88); an image libvips cannot render is legacy's labelled link, and a build without libvips answers
// UNAVAILABLE.
func TestMemoImagesKeepLegacysLimits(t *testing.T) {
	recorded := func(content string) func(context.Context, uuid.UUID) (app.FileDownload, app.BlobReader, error) {
		return func(context.Context, uuid.UUID) (app.FileDownload, app.BlobReader, error) {
			return app.FileDownload{Hash: sha256.Sum256([]byte(content)), Size: int64(len(content))}, struct {
				*bytes.Reader
				io.Closer
			}{bytes.NewReader([]byte("stored")), io.NopCloser(nil)}, nil
		}
	}
	open := recorded("stored")
	size := 0
	_, err := memoImage(t.Context(), open, fakeImaging{width: 4097, height: 4097}, uuid.New(), &size)
	require.ErrorContains(t, err, "Memo PDF image supports at most 16777216 source pixels")
	for range 2 {
		normalised, err := memoImage(t.Context(), open, fakeImaging{width: 1536, height: 1536, out: 800_000}, uuid.New(), &size)
		require.NoError(t, err)
		require.Len(t, normalised, 800_000)
	}
	require.Equal(t, 1_600_000, size, "the budget counts the normalised bytes")
	size = memoImageBytes - 10
	_, err = memoImage(t.Context(), open, fakeImaging{width: 10, height: 10, out: 11}, uuid.New(), &size)
	require.ErrorContains(t, err, "Memo PDF images exceed the 16 MiB normalized size limit")
	_, err = memoImage(t.Context(), open, fakeImaging{width: 10, height: 10, err: errors.New("unsupported")}, uuid.New(), &size)
	require.ErrorIs(t, err, errMemoUnrenderable)
	_, err = memoImage(t.Context(), open, nil, uuid.New(), &size)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	_, err = memoImage(t.Context(), recorded("forged"), fakeImaging{width: 10, height: 10, out: 1}, uuid.New(), new(int))
	require.ErrorContains(t, err, "mismatch", "bytes that are not the recorded ones")
	require.NotErrorIs(t, err, errMemoUnrenderable, "a refused memo, not a labelled link")
}

// TestMemoPagesKeepTheirSize: a word wider than the page wraps at scale 1 rather than shrinking the memo, and an empty memo is one A4
// page.
func TestMemoPagesKeepTheirSize(t *testing.T) {
	fonts, err := memoFonts()
	require.NoError(t, err)
	word := strings.Repeat("x", 256)
	result, err := htmlpdf.Render(htmlpdf.Input{HTML: `<p>before <a href="https://example.org/` + word + `">` + word + `</a> after</p>`,
		CSS: []htmlpdf.Stylesheet{{Source: memoCSS}}, Fonts: fonts, Policy: memoPolicy},
		htmlpdf.Options{Page: htmlpdf.PageSizePt(memoPageW, memoSheetH).WithMarginPt(memoMargin), EmbedAllFonts: true})
	require.NoError(t, err)
	require.InDelta(t, 1, result.Scale, 0)
	empty, err := memoPDF(t.Context(), "", memoImageSet{})
	require.NoError(t, err)
	printed, err := pdf0.Read(bytes.NewReader(empty), int64(len(empty)))
	require.NoError(t, err)
	require.Equal(t, 1, printed.PageCount())
	require.Equal(t, object.Array{object.Integer(0), object.Integer(0), object.Real(memoPageW), object.Real(memoPageH)},
		printed.PageList()[0].Get("MediaBox"))
}
