package whiteboardrender

import (
	"bytes"
	"image/png"
	"testing"

	yjs "github.com/antst/go-yjs/crdt"
)

func TestEmojiUsesColorInSavedPreview(t *testing.T) {
	for _, symbol := range []string{"⭐", "🚀"} {
		t.Run(symbol, func(t *testing.T) {
			doc := yjs.NewDoc("emoji-preview")
			defer doc.Destroy()
			addRenderElement(doc, map[string]any{
				"id": "emoji", "index": "a0", "type": "text", "width": 130., "height": 120.,
				"fontFamily": 1, "fontSize": 100., "text": symbol, "lineHeight": 1.2,
				"opacity": 100., "strokeColor": "#111111", "backgroundColor": "transparent",
			})
			out, err := Render(t.Context(), doc, nil)
			if err != nil {
				t.Fatal(err)
			}
			img, err := png.Decode(bytes.NewReader(out))
			if err != nil {
				t.Fatal(err)
			}
			colored := 0
			for y := range img.Bounds().Dy() {
				for x := range img.Bounds().Dx() {
					r, g, b, a := img.At(x, y).RGBA()
					if a > 0 && max(r, g, b)-min(r, g, b) > 0x1600 {
						colored++
					}
				}
			}
			t.Logf("%d colored pixels", colored)
			if colored == 0 {
				t.Fatal("preview drew only monochrome pixels")
			}
		})
	}
}
