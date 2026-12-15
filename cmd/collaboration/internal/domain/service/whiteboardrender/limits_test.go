package whiteboardrender

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io/fs"
	"math"
	"strconv"
	"strings"
	"testing"

	yjs "github.com/antst/go-yjs/crdt"
)

func TestAssetSVGRejectsUnsupportedAndExternalReferencesBeforeRendering(t *testing.T) {
	for name, source := range map[string]string{
		"entity":          `<!DOCTYPE svg SYSTEM "https://outside.invalid/entity"><svg/>`,
		"style import":    `<?xml-stylesheet href="https://outside.invalid/style"?><svg/>`,
		"comment only":    "<!-- no image -->",
		"bad XML":         "<svg><g></svg>",
		"two roots":       "<svg/><svg/>",
		"foreign root":    `<svg xmlns="https://outside.invalid/"/>`,
		"outside text":    "<svg/> unexpected",
		"nested":          "<svg>" + strings.Repeat("<g>", 33) + strings.Repeat("</g>", 33) + "</svg>",
		"too many nodes":  "<svg>" + strings.Repeat("<rect/>", 4_001) + "</svg>",
		"too many attrs":  "<svg" + strings.Repeat(` value="1"`, 65) + "/>",
		"input bound":     "<svg><!--" + strings.Repeat("a", 512<<10) + "--></svg>",
		"embedded script": "<svg><script/></svg>",
		"link to file":    `<svg><use href="file:///private"/></svg>`,
		"remote paint":    `<svg><rect fill="url(https://outside.invalid/a)"/></svg>`,
		"remote CSS":      `<svg><rect style="fill:url(https://outside.invalid/a)"/></svg>`,
		"encoded CSS":     `<svg><rect style="fill:ur\6c(x)"/></svg>`,
		"base URL":        `<svg xml:base="https://outside.invalid/"/>`,
		"event":           `<svg onload="anything"/>`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := checkAssetSVG(source); err == nil {
				t.Fatal("unsupported SVG passed the safe-asset validator")
			}
		})
	}
	if err := checkAssetSVG(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"><defs><path id="g" d="M0 0L1 1"/></defs><use href="#g" style="fill:url('#a');stroke:url(#b)"/></svg>`); err != nil {
		t.Fatalf("embedded, local-only paint was rejected: %v", err)
	}
}

func TestLargeAssetDownscalesAndDuplicateReusesThePreparedImage(t *testing.T) {
	doc := yjs.NewDoc("asset-budget")
	defer doc.Destroy()
	files := doc.GetMap("files")
	files.Set("a", "locator")
	files.Set("b", "locator")
	var original bytes.Buffer
	size := image.Pt(3000, 2000)
	if err := png.Encode(&original, image.NewRGBA(image.Rectangle{Max: size})); err != nil {
		t.Fatal(err)
	}
	calls := 0
	a := assetImages{locations: files, images: make(map[string]preparedAsset), loader: make(boardImages), load: func(_ context.Context, locator string, maxBytes int64) (string, []byte, error) {
		calls++
		if locator != "locator" || maxBytes != maxSourceBytes {
			t.Fatalf("unexpected asset request: %s, %d", locator, maxBytes)
		}
		return "image/png", original.Bytes(), nil
	}}
	first, err := a.get(t.Context(), "a")
	if err != nil || first.size != size {
		t.Fatalf("lost original geometry: %+v, %v", first, err)
	}
	second, err := a.get(t.Context(), "b")
	if err != nil || first.key != second.key || calls != 1 {
		t.Fatalf("duplicate loaded another image: %d, %v", calls, err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(a.loader[first.key]))
	if err != nil || cfg.Width != 1800 || cfg.Height != 1200 {
		t.Fatalf("did not preserve downscaled proportions: %+v, %v", cfg, err)
	}
	if _, _, err := normalizeRaster(t.Context(), "image/jpeg", original.Bytes()); !errors.Is(err, ErrInvalidScene) {
		t.Fatal("mismatched persisted MIME was accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := normalizeAsset(ctx, nil, "image/png", original.Bytes()); !errors.Is(err, context.Canceled) {
		t.Fatalf("asset validation ignored cancellation: %v", err)
	}
}

func TestDownscaledPhotosKeepTheirCropAndFlipInTheCompleteRender(t *testing.T) {
	doc := yjs.NewDoc("large-cropped-images")
	defer doc.Destroy()
	var raw bytes.Buffer
	photo := image.NewRGBA(image.Rect(0, 0, 3000, 2000))
	draw.Draw(photo, image.Rect(0, 0, 750, 2000), image.NewUniform(color.RGBA{R: 255, A: 255}), image.Point{}, draw.Src)
	draw.Draw(photo, image.Rect(750, 0, 3000, 2000), image.NewUniform(color.RGBA{B: 255, A: 255}), image.Point{}, draw.Src)
	if err := png.Encode(&raw, photo); err != nil {
		t.Fatal(err)
	}
	for i, x := range []float64{0, 180} {
		key := strconv.Itoa(i)
		doc.GetMap("files").Set(key, key)
		addRenderElement(doc, map[string]any{
			"id": key, "index": "a" + key, "type": "image", "fileId": key, "x": x,
			"width": 150., "height": 100., "opacity": 100., "strokeColor": "transparent", "backgroundColor": "transparent",
			"scale": yjs.ArrayAny{-1., 1.},
			"crop":  yjs.MakeObject("x", 0., "y", 0., "width", 1500., "height", 1000., "naturalWidth", 3000., "naturalHeight", 2000.),
		})
	}
	// This witness checks pixel fidelity under the race detector. The production entry point owns the deadline.
	data, err := render(t.Context(), doc, nil, func(context.Context, string, int64) (string, []byte, error) {
		return "image/png", raw.Bytes(), nil
	}, sceneWidth, sceneHeight, nil)
	if err != nil {
		t.Fatal(err)
	}
	output, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	bounds := output.Bounds()
	for _, x := range []int{160, bounds.Dx() - 450} {
		left, right := color.RGBAModel.Convert(output.At(x, bounds.Dy()/2)).(color.RGBA),
			color.RGBAModel.Convert(output.At(x+280, bounds.Dy()/2)).(color.RGBA)
		if left.B != 255 || left.R != 0 || right.R != 255 || right.B != 0 {
			t.Fatalf("zoom and flip produced the wrong colors across the cropped image: %v, %v", left, right)
		}
	}
}

func TestBadSavedImageIsMarkedInPreviewsAndRefusedForSigning(t *testing.T) {
	pixels := image.NewRGBA(image.Rect(0, 0, 4, 4))
	pixels.Set(0, 0, color.Black)
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, pixels); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		props map[string]any
		data  []byte
	}{
		{"empty asset", nil, nil},
		{"truncated after image header", nil, pngData.Bytes()[:35]},
		{"invalid flip", map[string]any{"scale": yjs.ArrayAny{3., 1.}}, pngData.Bytes()},
		{"crop leaves stored image", map[string]any{"crop": yjs.MakeObject("x", 3., "y", 0., "width", 2., "height", 2., "naturalWidth", 4., "naturalHeight", 4.)}, pngData.Bytes()},
		{"dimensions of asset changed", map[string]any{"crop": yjs.MakeObject("x", 1., "y", 0., "width", 2., "height", 2., "naturalWidth", 8., "naturalHeight", 4.)}, pngData.Bytes()},
		{"crop transform overflows", map[string]any{"crop": yjs.MakeObject("x", 1., "y", 0., "width", math.SmallestNonzeroFloat64, "height", 2., "naturalWidth", 4., "naturalHeight", 4.)}, pngData.Bytes()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := yjs.NewDoc(tc.name)
			defer doc.Destroy()
			doc.GetMap("files").Set("asset", "locator")
			props := map[string]any{
				"id": "image", "index": "a0", "type": "image", "width": 64., "height": 48.,
				"fileId": "asset", "opacity": 100., "strokeColor": "transparent", "backgroundColor": "transparent",
				"scale": yjs.ArrayAny{1., 1.},
			}
			for k, v := range tc.props {
				props[k] = v
			}
			addRenderElement(doc, props)
			out, err := Render(t.Context(), doc, func(_ context.Context, locator string, _ int64) (string, []byte, error) {
				if locator != "locator" {
					t.Fatal("wrong persisted asset")
				}
				return "image/png", tc.data, nil
			})
			if !errors.Is(err, ErrInvalidScene) || out != nil {
				t.Fatalf("invalid image did not refuse the signing rendition: %v", err)
			}
			var reasons []error
			out, err = RenderPreview(t.Context(), doc, nil, func(_ context.Context, _ string, _ int64) (string, []byte, error) {
				return "image/png", tc.data, nil
			}, func(err error) {
				reasons = append(reasons, err)
			})
			if err != nil || len(reasons) != 1 {
				t.Fatalf("preview did not recover with a reason: %v, %v", err, reasons)
			}
			if _, err := png.Decode(bytes.NewReader(out)); err != nil {
				t.Fatalf("placeholder PNG is invalid: %v", err)
			}
		})
	}
}

func TestAVIFCompatibleBrandUsesTheBoundedNativeDecoder(t *testing.T) {
	raw, err := fs.ReadFile(browserFixtures(t), "codecs-full.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct{ Assets map[string]string }
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, asset := range fixture.Assets {
		if !strings.HasPrefix(asset, "data:image/avif;base64,") {
			continue
		}
		source, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(asset, "data:image/avif;base64,"))
		if err != nil || len(source) < 20 || string(source[4:8]) != "ftyp" {
			t.Fatal("missing valid AVIF fixture")
		}
		want, pixels, err := normalizeRaster(t.Context(), "image/avif", source)
		if err != nil {
			t.Fatal(err)
		}
		// Change only the major brand, retaining the AVIF compatible brand.
		copy(source[8:12], "mif1")
		got, actual, err := normalizeRaster(t.Context(), "image/avif", source)
		if err != nil || !bytes.Equal(got, want) || actual != pixels {
			t.Fatalf("valid compatible-brand AVIF did not preserve its output: %v", err)
		}
		return
	}
	t.Fatal("no AVIF asset in the browser corpus")
}
