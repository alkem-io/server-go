package whiteboardrender

import (
	"bytes"
	"regexp"
	"testing"

	yjs "github.com/antst/go-yjs/crdt"
)

// TestPDFIsOnePageHoldingTheScenesPNG is the whiteboard path: a scene with a labeled arrow, whose
// <mask> aster's PDF path refuses in SVG, becomes one page holding the renderer's PNG of the whole scene.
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
	png, err := Render(t.Context(), doc, nil) // the call the preview makes
	if err != nil {
		t.Fatal(err)
	}
	pdf, err := PDF(t.Context(), png)
	if err != nil {
		t.Fatal(err)
	}
	pages := regexp.MustCompile(`/Type\s*/Page\b`).FindAll(pdf, -1)
	if !bytes.HasPrefix(pdf, []byte("%PDF-")) || len(pages) != 1 || !regexp.MustCompile(`/Subtype\s*/Image\s*/Width\s*1800\s*/Height\s*720`).Match(pdf) {
		t.Fatalf("want one PDF page holding the 1800x720 scene image; %d pages in %d bytes", len(pages), len(pdf))
	}
}
