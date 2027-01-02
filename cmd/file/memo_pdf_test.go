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

// fakeImaging stands in for libvips: the image's size from its header, and the chain's output or failure; edges records the
// edge each chain fits to.
type fakeImaging struct {
	width, height, out int
	err                error
	edges              *[]int
}

func (f fakeImaging) MeasureDims(context.Context, io.Reader, string) (int, int, error) {
	return f.width, f.height, nil
}
func (f fakeImaging) FlattenedJPEG(_ context.Context, _ []byte, edge, _ int) ([]byte, error) {
	if f.edges != nil {
		*f.edges = append(*f.edges, edge)
	}
	return make([]byte, f.out), f.err
}

// memoRecorded opens content as a stored image's original bytes, its recorded hash and size those of recorded.
func memoRecorded(recorded, content string) memoOpen {
	return func(context.Context, uuid.UUID, func(int, int) (int, int)) (app.FileDownload, app.BlobReader, error) {
		return app.FileDownload{Hash: sha256.Sum256([]byte(recorded)), Size: int64(len(recorded))}, struct {
			*bytes.Reader
			io.Closer
		}{bytes.NewReader([]byte(content)), io.NopCloser(nil)}, nil
	}
}

// TestMemoImagesUseSizeLevelsWithoutAggregateLimits: a memo with 30 of its own images (above the removed 20) whose normalised JPEGs
// total 40 MiB (above the removed 16 MiB) prepares every image, and a large photo is read at the size level its box needs (#245); an
// image libvips cannot render is legacy's labelled link (memo.pdf.image.resolver.ts:56-88), and a build without libvips answers
// UNAVAILABLE.
func TestMemoImagesUseSizeLevelsWithoutAggregateLimits(t *testing.T) {
	recorded := func(content string) memoOpen { return memoRecorded(content, "stored") }
	open := recorded("stored")
	photo, err := memoImage(t.Context(), open, fakeImaging{width: 8660, height: 5773, out: 1}, uuid.New())
	require.NoError(t, err, "a large photo is read at the needed size level")
	require.Len(t, photo, 1)
	owned := make([]uuid.UUID, 30)
	var body strings.Builder
	for i := range owned {
		owned[i] = uuid.New()
		body.WriteString(`<img alt="picture" src="/api/files/` + owned[i].String() + `">`)
	}
	each := fakeImaging{out: 40<<20/len(owned) + 1}
	_, images, err := memoPage(t.Context(), []byte("<p>"+body.String()+"</p>"), owned, open, each, "https://memo.example.test")
	require.NoError(t, err)
	require.Len(t, images, len(owned), "every one of the memo's 30 images is prepared")
	total := 0
	for _, data := range images {
		total += len(data)
	}
	require.GreaterOrEqual(t, total, 40<<20, "the prepared images total at least 40 MiB")
	_, err = memoImage(t.Context(), open, fakeImaging{err: errors.New("unsupported")}, uuid.New())
	require.ErrorIs(t, err, errMemoUnrenderable)
	_, err = memoImage(t.Context(), open, nil, uuid.New())
	require.ErrorIs(t, err, domain.ErrUnavailable)
	_, err = memoImage(t.Context(), recorded("forged"), fakeImaging{out: 1}, uuid.New())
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

// TestMemoImagesAskTheSizeLevelTheirBoxNeeds: a memo image's box is at most the A4 text column, at 150 DPI 1074 × 1588 pixels; the
// read asks that of the recorded size, and the chain fits the image to the box's larger side (#245).
func TestMemoImagesAskTheSizeLevelTheirBoxNeeds(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		width, height         int
		needWidth, needHeight int
	}{
		{"large landscape photo: the column's width", 8660, 5773, 1074, 716},
		{"large portrait photo: the column's height", 4000, 6000, 1059, 1588},
		{"small image: the same box, which no size level enlarges", 300, 200, 1074, 716},
		{"unmeasured image", 0, 0, 0, 0},
	} {
		width, height := memoImageNeed(tc.width, tc.height)
		require.Equal(t, [2]int{tc.needWidth, tc.needHeight}, [2]int{width, height}, tc.name)
	}
	asked, edges := [2]int{}, []int{}
	cached := func(_ context.Context, _ uuid.UUID, need func(int, int) (int, int)) (app.FileDownload, app.BlobReader, error) {
		asked[0], asked[1] = need(8660, 5773)
		return app.FileDownload{Hash: sha256.Sum256([]byte("original")), Size: 22 << 20, SizeLevel: "screen"}, struct {
			*bytes.Reader
			io.Closer
		}{bytes.NewReader([]byte("copy")), io.NopCloser(nil)}, nil
	}
	_, err := memoImage(t.Context(), cached, fakeImaging{width: 2160, height: 1440, out: 1, edges: &edges}, uuid.New())
	require.NoError(t, err, "a cached copy is not checked against the original's recorded hash")
	require.Equal(t, [2]int{1074, 716}, asked)
	require.Equal(t, []int{1074}, edges, "fitted to its box at 150 DPI, not a fixed edge")
}
