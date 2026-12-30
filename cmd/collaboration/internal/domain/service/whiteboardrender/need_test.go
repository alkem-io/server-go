package whiteboardrender

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"testing"

	yjs "github.com/antst/go-yjs/crdt"
	"github.com/stretchr/testify/require"
)

// TestLoaderIsAskedTheSizeEachImageIsDrawnAt: the renderer hands the loader the pixel size each image is drawn at on the
// 1800×720 output, the largest over the elements showing it and the whole image where a crop shows part of it, for the loader
// to read the smallest cached size level that covers it (#245). A board padded to 620×420 scene units is drawn at 720/420.
func TestLoaderIsAskedTheSizeEachImageIsDrawnAt(t *testing.T) {
	var stored bytes.Buffer
	require.NoError(t, png.Encode(&stored, image.NewRGBA(image.Rect(0, 0, 30, 20))))
	photo := func(id, file string, x, width, height float64, extra map[string]any) map[string]any {
		props := map[string]any{
			"id": id, "index": "a" + id, "type": "image", "fileId": file, "x": x, "y": 0., "width": width, "height": height,
			"opacity": 100., "strokeColor": "transparent", "backgroundColor": "transparent", "scale": yjs.ArrayAny{1., 1.},
		}
		for k, v := range extra {
			props[k] = v
		}
		return props
	}
	far := map[string]any{
		"id": "far", "index": "b0", "type": "rectangle", "x": 5900., "y": 0., "width": 100., "height": 100., "opacity": 100.,
		"strokeWidth": 1., "strokeStyle": "solid", "fillStyle": "solid", "strokeColor": "#ff0000", "backgroundColor": "#ff0000", "seed": 1.,
	}
	crop := map[string]any{"crop": yjs.MakeObject("x", 0., "y", 0., "width", 1500., "height", 1000., "naturalWidth", 3000., "naturalHeight", 2000.)}
	for _, tc := range []struct {
		name     string
		elements []map[string]any
		need     image.Point
	}{
		{"photo alone: its box across the output", []map[string]any{photo("a", "photo", 0, 600, 400, nil)}, image.Pt(1029, 686)},
		{"the same image twice: the larger box", []map[string]any{photo("a", "photo", 0, 300, 200, nil), photo("b", "again", 0, 600, 400, nil)}, image.Pt(1029, 686)},
		{"a crop of half its width: the whole image twice the box", []map[string]any{photo("a", "photo", 0, 600, 400, crop)}, image.Pt(2058, 1372)},
		{"photo in a wide board: a small box", []map[string]any{photo("a", "photo", 0, 600, 400, nil), far}, image.Pt(180, 120)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := yjs.NewDoc(tc.name)
			defer doc.Destroy()
			doc.GetMap("files").Set("photo", "stored")
			doc.GetMap("files").Set("again", "stored")
			for _, e := range tc.elements {
				addRenderElement(doc, e)
			}
			for name, render := range map[string]func(AssetLoader) error{
				"signing": func(load AssetLoader) error { _, err := Render(t.Context(), doc, load); return err },
				"preview": func(load AssetLoader) error {
					_, err := RenderPreview(t.Context(), doc, nil, load, func(err error) { t.Errorf("preview omitted content: %v", err) })
					return err
				},
			} {
				var asked []image.Point
				require.NoError(t, render(func(_ context.Context, locator string, need image.Point, limit int64) (string, []byte, error) {
					require.Equal(t, []any{"stored", int64(maxSourceBytes)}, []any{locator, limit})
					asked = append(asked, need)
					return "image/png", stored.Bytes(), nil
				}), name)
				require.Equal(t, []image.Point{tc.need}, asked, "%s: one read at the drawn size", name)
			}
		})
	}
}
