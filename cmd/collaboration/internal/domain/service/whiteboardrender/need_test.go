package whiteboardrender

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math"
	"testing"

	yjs "github.com/antst/go-yjs/crdt"
	"github.com/stretchr/testify/require"
)

// TestLoaderIsAskedTheSizeEachImageIsDrawnAt: the renderer hands the loader the pixel size each image is drawn at on its output,
// the 1800×720 preview or the board-shaped PDF page at 150 DPI, the largest over the elements showing it and the whole image where
// a crop shows part of it, for the loader to read the smallest cached size level that covers it (#245). The board is padded by
// 10 scene units on each side.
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
	drawn := func(output func(float64, float64) (int, int), view, size [2]float64) image.Point {
		width, height := output(view[0], view[1])
		scale := min(float64(width)/view[0], float64(height)/view[1])
		return image.Pt(int(math.Ceil(size[0]*scale)), int(math.Ceil(size[1]*scale)))
	}
	require.Equal(t, image.Pt(1029, 686), drawn(previewSize, [2]float64{620, 420}, [2]float64{600, 400}), "720/420 output pixels per unit")
	for _, tc := range []struct {
		name       string
		elements   []map[string]any
		view, size [2]float64
	}{
		{"photo alone: its box across the output", []map[string]any{photo("a", "photo", 0, 600, 400, nil)}, [2]float64{620, 420}, [2]float64{600, 400}},
		{"the same image twice: the larger box", []map[string]any{photo("a", "photo", 0, 300, 200, nil), photo("b", "again", 0, 600, 400, nil)}, [2]float64{620, 420}, [2]float64{600, 400}},
		{"a crop of half its width: the whole image twice the box", []map[string]any{photo("a", "photo", 0, 600, 400, crop)}, [2]float64{620, 420}, [2]float64{1200, 800}},
		{"photo in a wide board: a small box", []map[string]any{photo("a", "photo", 0, 600, 400, nil), far}, [2]float64{6020, 420}, [2]float64{600, 400}},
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
				"pdf": func(load AssetLoader) error { _, err := RenderPDF(t.Context(), doc, load); return err },
			} {
				output := previewSize
				if name == "pdf" {
					output = pdfSize
				}
				var asked []image.Point
				require.NoError(t, render(func(_ context.Context, locator string, need image.Point, limit int64) (string, []byte, error) {
					require.Equal(t, []any{"stored", int64(maxSourceBytes)}, []any{locator, limit})
					asked = append(asked, need)
					return "image/png", stored.Bytes(), nil
				}), name)
				require.Equal(t, []image.Point{drawn(output, tc.view, tc.size)}, asked, "%s: one read at the drawn size", name)
			}
		})
	}
}

// TestUnreadableImageIsLoadedOnceForAllItsPlacements: a loader answer the renderer cannot use (ErrInvalidScene, or a body above
// the stored byte bound) is kept for its locator like a prepared image, so the image's other placements read nothing again;
// each placement is still reported and drawn as the placeholder. A transport error is not kept.
func TestUnreadableImageIsLoadedOnceForAllItsPlacements(t *testing.T) {
	doc := yjs.NewDoc("unreadable")
	defer doc.Destroy()
	doc.GetMap("files").Set("photo", "stored")
	doc.GetMap("files").Set("again", "stored")
	for i, file := range []string{"photo", "again", "photo"} {
		addRenderElement(doc, map[string]any{
			"id": fmt.Sprint(i), "index": fmt.Sprintf("a%d", i), "type": "image", "fileId": file, "x": float64(100 * i), "y": 0.,
			"width": 80., "height": 60., "opacity": 100., "strokeColor": "transparent", "backgroundColor": "transparent",
			"scale": yjs.ArrayAny{1., 1.},
		})
	}
	for name, answer := range map[string]func() (string, []byte, error){
		"refused by the loader": func() (string, []byte, error) { return "", nil, fmt.Errorf("original too large: %w", ErrInvalidScene) },
		"above the byte bound":  func() (string, []byte, error) { return "image/png", make([]byte, maxSourceBytes+1), nil },
	} {
		loads, reports := 0, 0
		_, err := RenderPreview(t.Context(), doc, nil, func(context.Context, string, image.Point, int64) (string, []byte, error) {
			loads++
			return answer()
		}, func(err error) {
			require.ErrorIs(t, err, ErrInvalidScene)
			reports++
		})
		require.NoError(t, err, name)
		require.Equal(t, []int{1, 3}, []int{loads, reports}, "%s: one read, every placement reported", name)
	}
	transport, loads := errors.New("connection reset"), 0
	load := func(context.Context, string, image.Point, int64) (string, []byte, error) {
		loads++
		return "", nil, transport
	}
	_, err := Render(t.Context(), doc, load)
	require.ErrorIs(t, err, transport)
	_, err = Render(t.Context(), doc, load)
	require.ErrorIs(t, err, transport)
	require.Equal(t, 2, loads, "a transport error is read again by the next render")
}
