package whiteboardrender

import (
	"bytes"
	"math"
	"regexp"
	"strconv"
	"testing"

	yjs "github.com/antst/go-yjs/crdt"
	"github.com/stretchr/testify/require"
)

// TestPDFIsOnePageHoldingTheScenesPNG is the whiteboard path: a scene with a labeled arrow, whose <mask> aster's PDF path
// refuses in SVG, becomes one page holding the renderer's PNG of the whole scene, rendered on its own: shaped like the board,
// with the pixels of an A4 page at 150 DPI, and the page as large as those pixels at 150 DPI (#245).
func TestPDFIsOnePageHoldingTheScenesPNG(t *testing.T) {
	doc := yjs.NewDoc("labeled-arrow")
	defer doc.Destroy()
	addRenderElement(doc, map[string]any{
		"id": "arrow", "index": "a0", "type": "arrow", "x": 0., "y": 0., "width": 300., "height": 0., "opacity": 100.,
		"strokeWidth": 2., "strokeStyle": "solid", "strokeColor": "#1e1e1e", "backgroundColor": "transparent", "seed": 7.,
		"points": yjs.ArrayAny{yjs.ArrayAny{0., 0.}, yjs.ArrayAny{300., 0.}}, "endArrowhead": "arrow",
		"boundElements": yjs.ArrayAny{map[string]any{"id": "label", "type": "text"}},
	})
	addRenderElement(doc, map[string]any{
		"id": "label", "index": "a1", "type": "text", "x": 120., "y": -12., "width": 60., "height": 25., "opacity": 100.,
		"text": "label", "originalText": "label", "fontSize": 20., "fontFamily": 5., "lineHeight": 1.25, "textAlign": "center",
		"verticalAlign": "middle", "containerId": "arrow", "strokeColor": "#1e1e1e", "backgroundColor": "transparent",
	})
	pdf, err := RenderPDF(t.Context(), doc, nil)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(pdf, []byte("%PDF-")))
	require.Len(t, regexp.MustCompile(`/Type\s*/Page\b`).FindAll(pdf, -1), 1, "one page")
	image := regexp.MustCompile(`/Subtype\s*/Image\s*/Width\s*(\d+)\s*/Height\s*(\d+)`).FindSubmatch(pdf)
	box := regexp.MustCompile(`/MediaBox\s*\[\s*0\s+0\s+([0-9.]+)\s+([0-9.]+)\s*\]`).FindSubmatch(pdf)
	require.NotNil(t, image, "the scene's image")
	require.NotNil(t, box, "the page's box")
	number := func(raw []byte) float64 {
		value, err := strconv.ParseFloat(string(raw), 64)
		require.NoError(t, err)
		return value
	}
	width, height := number(image[1]), number(image[2])
	require.InEpsilon(t, 595.28*841.89*150/72*150/72, width*height, 0.005, "an A4 page's pixels at 150 DPI")
	require.Greater(t, width/height, 2.5, "shaped like the wide board, not the preview's banner")
	require.InDelta(t, width*72/150, number(box[1]), 0.01, "the page is the image at 150 DPI")
	require.InDelta(t, height*72/150, number(box[2]), 0.01)
}

// TestPDFPageIsShapedLikeTheBoard: an A4-shaped board gives an A4 page at 150 DPI, any other shape the same area, and a board
// longer than the largest page PDF readers open is centred on that page.
func TestPDFPageIsShapedLikeTheBoard(t *testing.T) {
	for _, tc := range []struct {
		name          string
		width, height float64
		want          [2]int
	}{
		{"A4 portrait", 1, math.Sqrt2, [2]int{1240, 1754}},
		{"square", 500, 500, [2]int{1475, 1475}},
		{"the preview's 2.5:1", 1800, 720, [2]int{2332, 933}},
	} {
		width, height := pdfSize(tc.width, tc.height)
		require.Equal(t, tc.want, [2]int{width, height}, tc.name)
	}
	width, height := pdfSize(100000, 20)
	require.InDelta(t, 14400, float64(width)*72/150, 1, "the longest page side")
	require.Equal(t, [2]int{width, height}, func() [2]int { w, h := pdfSize(1e9, 20); return [2]int{w, h} }(), "no longer page")
}
