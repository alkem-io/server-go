package whiteboardrender

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/mgilbir/aster"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/logging"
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

func TestPaintBoundRejectsGrowthBeforeWriting(t *testing.T) {
	buffer := &paintBuffer{data: make([]byte, paintCapacity-1)}
	buffer.writeString("x")
	require.Equal(t, paintCapacity, buffer.Len())
	require.Equal(t, paintCapacity, cap(buffer.data))
	require.Panics(t, func() { _, _ = buffer.Write([]byte("x")) })
	require.Equal(t, paintCapacity, buffer.Len())
}

func TestHugeHatchAndFreehandKeepDrawableNeighbours(t *testing.T) {
	points := make([]vec, 45000)
	for i := range points {
		points[i] = vec{float64(i%2)*30 + 30, float64(i%3) + 10}
	}
	for _, invalid := range []savedElement{
		{Type: "rectangle", Width: 1e6, Height: 1e6, BackgroundColor: "#000000", StrokeColor: "#000000",
			FillStyle: "hachure", Roughness: 2, Seed: 19, Opacity: 100},
		{Type: "freedraw", Points: points, StrokeWidth: 1, StrokeColor: "#000000", Opacity: 100},
	} {
		t.Run(invalid.Type, func(t *testing.T) {
			red := savedElement{Type: "rectangle", Width: 25, Height: 25, StrokeColor: "#ff0000", BackgroundColor: "#ff0000",
				FillStyle: "solid", Opacity: 100, Seed: 58}
			green := red
			green.X, green.StrokeColor, green.BackgroundColor = 75, "#00ff00", "#00ff00"
			items := []savedElement{red, invalid, green}
			strict := scenePainter{}
			err := strict.paint(t.Context(), items)
			require.ErrorIs(t, err, ErrInvalidScene)
			require.Contains(t, fmt.Sprint(logging.ErrorDetails(err).Interface), "exceeds paint bound")
			require.Regexp(t, fmt.Sprintf(`\d+ bytes built and \d+ more needed, paintCapacity %d`, paintCapacity), fmt.Sprint(logging.ErrorDetails(err).Interface))

			var degraded []error
			preview := scenePainter{report: func(err error) { degraded = append(degraded, err) }}
			require.NoError(t, preview.paint(t.Context(), items))
			require.Len(t, degraded, 1)
			require.Contains(t, fmt.Sprint(logging.ErrorDetails(degraded[0]).Interface), "exceeds paint bound")
			require.LessOrEqual(t, cap(preview.svg.data), paintCapacity)
			engine, err := aster.New()
			require.NoError(t, err)
			defer func() { _ = engine.Close() }()
			svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="100" height="25">%s</svg>`, preview.svg.String())
			output, err := engine.SVGToPNG(svg, aster.WithContext(t.Context()))
			require.NoError(t, err)
			img, err := png.Decode(bytes.NewReader(output))
			require.NoError(t, err)
			require.Equal(t, color.NRGBA{R: 255, A: 255}, color.NRGBAModel.Convert(img.At(10, 10)))
			require.Equal(t, color.NRGBA{G: 255, A: 255}, color.NRGBAModel.Convert(img.At(90, 10)))
		})
	}
}

// TestKeptRenderLimitsNameTheLimitAndTheSize: each kept render bound says which
// bound fired, its value and the size it measured.
func TestKeptRenderLimitsNameTheLimitAndTheSize(t *testing.T) {
	diagnostic := func(err error) string { return fmt.Sprint(logging.ErrorDetails(err).Interface) }
	var small bytes.Buffer
	require.NoError(t, png.Encode(&small, image.NewRGBA(image.Rect(0, 0, 4, 4))))
	assets := func(bytesUsed int, raw []byte) *assetImages {
		doc := yjs.NewDoc("kept-limits")
		t.Cleanup(doc.Destroy)
		files := doc.GetMap("files")
		files.Set("a", "locator")
		return &assetImages{locations: files, images: make(map[string]preparedAsset), loader: make(boardImages), bytes: bytesUsed,
			load: func(context.Context, string, image.Point, int64) (string, []byte, error) {
				return "image/png", raw, nil
			}}
	}

	t.Run("maxSourceBytes", func(t *testing.T) {
		_, err := assets(0, make([]byte, maxSourceBytes+1)).get(t.Context(), "a")
		require.Contains(t, diagnostic(err), fmt.Sprintf("whiteboard asset a of %d bytes exceeds maxSourceBytes %d", maxSourceBytes+1, maxSourceBytes))
	})
	t.Run("maxSourcePixels", func(t *testing.T) {
		var big bytes.Buffer
		require.NoError(t, png.Encode(&big, image.NewGray(image.Rect(0, 0, 4097, 4097))))
		_, _, err := normalizeRaster(t.Context(), "image/png", big.Bytes(), maxSourcePixels, 0)
		require.Contains(t, diagnostic(err), fmt.Sprintf("stored image of 4097x4097 pixels exceeds its decode bound of %d pixels", maxSourcePixels))
	})
	t.Run("maxPreparedBytes", func(t *testing.T) {
		_, err := assets(maxPreparedBytes, small.Bytes()).get(t.Context(), "a")
		var measured int
		_, scanErr := fmt.Sscanf(diagnostic(err), "whiteboard asset a: prepared images would take %d bytes, over maxPreparedBytes "+strconv.Itoa(maxPreparedBytes), &measured)
		require.NoError(t, scanErr, diagnostic(err))
		require.Greater(t, measured, maxPreparedBytes)
	})
	t.Run("maxLiveElements", func(t *testing.T) {
		doc := yjs.NewDoc("kept-limits-elements")
		defer doc.Destroy()
		scene := doc.GetMap("elements")
		for i := range maxLiveElements + 1 {
			scene.Set(strconv.Itoa(i), "unread")
		}
		require.PanicsWithError(t, fmt.Sprintf("saved scene has %d live elements, over maxLiveElements %d", maxLiveElements+1, maxLiveElements),
			func() { savedElements(doc, func(error) {}) })
	})
}

func TestZeroStrokeHatchStillHasAPositiveScanStep(t *testing.T) {
	require.Positive(t, math.Round(hachureGap(0)))
	require.Equal(t, 8., hachureGap(2))
	p := scenePainter{}
	require.NoError(t, p.paint(t.Context(), []savedElement{
		{Type: "rectangle", Width: 40, Height: 30, BackgroundColor: "#000000", StrokeColor: "#000000",
			FillStyle: "hachure", Roughness: 2, Seed: 19, Opacity: 100},
	}))
}

func TestDecoderTakesAtMostAScreenLevelAndDuplicateReusesThePreparedImage(t *testing.T) {
	doc := yjs.NewDoc("asset-budget")
	defer doc.Destroy()
	files := doc.GetMap("files")
	files.Set("a", "locator")
	files.Set("b", "locator")
	encode := func(size image.Point) []byte {
		var out bytes.Buffer
		if err := png.Encode(&out, image.NewRGBA(image.Rectangle{Max: size})); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	// The file service's screen level of a 3000×2000 photo, and the photo itself, which it serves only when it could not write
	// that copy.
	screen, original := encode(image.Pt(2160, 1440)), encode(image.Pt(3000, 2000))
	calls := 0
	a := assetImages{locations: files, images: make(map[string]preparedAsset), loader: make(boardImages), load: func(_ context.Context, locator string, _ image.Point, maxBytes int64) (string, []byte, error) {
		calls++
		if locator != "locator" || maxBytes != maxSourceBytes {
			t.Fatalf("unexpected asset request: %s, %d", locator, maxBytes)
		}
		return "image/png", screen, nil
	}}
	first, err := a.get(t.Context(), "a")
	if err != nil || first.size != image.Pt(2160, 1440) {
		t.Fatalf("lost the size level's geometry: %+v, %v", first, err)
	}
	second, err := a.get(t.Context(), "b")
	if err != nil || first.key != second.key || calls != 1 {
		t.Fatalf("duplicate loaded another image: %d, %v", calls, err)
	}
	if _, _, err := normalizeAsset(t.Context(), nil, "image/png", original); !errors.Is(err, ErrInvalidScene) {
		t.Fatalf("an original the file service did not scale was decoded: %v", err)
	}
	if _, _, err := normalizeRaster(t.Context(), "image/jpeg", screen, screenPixels, 0); !errors.Is(err, ErrInvalidScene) {
		t.Fatal("mismatched persisted MIME was accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := normalizeAsset(ctx, nil, "image/png", screen); !errors.Is(err, context.Canceled) {
		t.Fatalf("asset validation ignored cancellation: %v", err)
	}
}

// TestVectorIsRasterisedAtItsOwnSizeAndFittedToThePreviewWidth: a vector keeps its own path. It is rasterised at its own size,
// fitted to 1800 pixels on its longer side and keeps its own size for the crop a board saved; one above the rasterizer's
// 16-megapixel limit is refused.
func TestVectorIsRasterisedAtItsOwnSizeAndFittedToThePreviewWidth(t *testing.T) {
	engine, err := aster.New(aster.WithMemoryLimit(renderMemory))
	require.NoError(t, err)
	defer func() { _ = engine.Close() }()
	vector := func(size image.Point) []byte {
		return fmt.Appendf(nil, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d"><rect width="100%%" height="100%%" fill="#0000ff"/></svg>`, size.X, size.Y)
	}
	for size, want := range map[image.Point]image.Point{{3200, 1800}: {1800, 1013}, {1200, 800}: {1200, 800}} {
		raster, got, err := normalizeAsset(t.Context(), engine, "image/svg+xml", vector(size))
		require.NoError(t, err, size)
		cfg, err := png.DecodeConfig(bytes.NewReader(raster))
		require.NoError(t, err, size)
		require.Equal(t, [2]image.Point{size, want}, [2]image.Point{got, image.Pt(cfg.Width, cfg.Height)}, size)
	}
	_, _, err = normalizeAsset(t.Context(), engine, "image/svg+xml", vector(image.Pt(6000, 4000)))
	require.ErrorIs(t, err, ErrInvalidScene)
	// a crop saved against the vector's own size is drawn by the signing render and the preview, though its raster was fitted
	doc := yjs.NewDoc("cropped-vector")
	defer doc.Destroy()
	doc.GetMap("files").Set("asset", "locator")
	addRenderElement(doc, map[string]any{
		"id": "image", "index": "a0", "type": "image", "width": 160., "height": 90., "fileId": "asset", "opacity": 100.,
		"strokeColor": "transparent", "backgroundColor": "transparent", "scale": yjs.ArrayAny{1., 1.},
		"crop": yjs.MakeObject("x", 0., "y", 0., "width", 1600., "height", 900., "naturalWidth", 3200., "naturalHeight", 1800.),
	})
	load := func(context.Context, string, image.Point, int64) (string, []byte, error) {
		return "image/svg+xml", vector(image.Pt(3200, 1800)), nil
	}
	_, err = Render(t.Context(), doc, load)
	require.NoError(t, err, "the signing render refused the cropped vector")
	_, err = RenderPreview(t.Context(), doc, nil, load, func(err error) { t.Errorf("the preview marked the cropped vector: %v", err) })
	require.NoError(t, err)
}

func TestDownscaledPhotosKeepTheirCropAndFlipInTheCompleteRender(t *testing.T) {
	doc := yjs.NewDoc("large-cropped-images")
	defer doc.Destroy()
	var raw bytes.Buffer
	// The screen level of a 3000×2000 photo: the crop keeps the photo's own size.
	photo := image.NewRGBA(image.Rect(0, 0, 2160, 1440))
	draw.Draw(photo, image.Rect(0, 0, 540, 1440), image.NewUniform(color.RGBA{R: 255, A: 255}), image.Point{}, draw.Src)
	draw.Draw(photo, image.Rect(540, 0, 2160, 1440), image.NewUniform(color.RGBA{B: 255, A: 255}), image.Point{}, draw.Src)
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
	data, err := Render(t.Context(), doc, func(context.Context, string, image.Point, int64) (string, []byte, error) {
		return "image/png", raw.Bytes(), nil
	})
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
	square := func(side int) []byte {
		return fmt.Appendf(nil, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%[1]d"><rect width="100%%" height="100%%"/></svg>`, side)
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
		// a vector's crop is checked against its own size exactly, as before: same proportions, or within a raster level's
		// rounding, still disagree
		{"size of vector changed", map[string]any{"crop": yjs.MakeObject("x", 1., "y", 0., "width", 2., "height", 2., "naturalWidth", 32., "naturalHeight", 32.)}, square(16)},
		{"vector a unit taller", map[string]any{"crop": yjs.MakeObject("x", 1., "y", 0., "width", 2., "height", 2., "naturalWidth", 16., "naturalHeight", 17.)}, square(16)},
		{"vector a unit wider", map[string]any{"crop": yjs.MakeObject("x", 1., "y", 0., "width", 2., "height", 2., "naturalWidth", 5., "naturalHeight", 4.)}, square(4)},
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
			mime := "image/png"
			if bytes.HasPrefix(tc.data, []byte("<svg")) {
				mime = "image/svg+xml"
			}
			out, err := Render(t.Context(), doc, func(_ context.Context, locator string, _ image.Point, _ int64) (string, []byte, error) {
				if locator != "locator" {
					t.Fatal("wrong persisted asset")
				}
				return mime, tc.data, nil
			})
			if !errors.Is(err, ErrInvalidScene) || out != nil {
				t.Fatalf("invalid image did not refuse the signing rendition: %v", err)
			}
			var reasons []error
			out, err = RenderPreview(t.Context(), doc, nil, func(_ context.Context, _ string, _ image.Point, _ int64) (string, []byte, error) {
				return mime, tc.data, nil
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
		want, pixels, err := normalizeRaster(t.Context(), "image/avif", source, screenPixels, 0)
		if err != nil {
			t.Fatal(err)
		}
		// Change only the major brand, retaining the AVIF compatible brand.
		copy(source[8:12], "mif1")
		got, actual, err := normalizeRaster(t.Context(), "image/avif", source, screenPixels, 0)
		if err != nil || !bytes.Equal(got, want) || actual != pixels {
			t.Fatalf("valid compatible-brand AVIF did not preserve its output: %v", err)
		}
		return
	}
	t.Fatal("no AVIF asset in the browser corpus")
}
