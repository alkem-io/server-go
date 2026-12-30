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
	if _, _, err := normalizeRaster(t.Context(), "image/jpeg", screen, screenPixels); !errors.Is(err, ErrInvalidScene) {
		t.Fatal("mismatched persisted MIME was accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := normalizeAsset(ctx, nil, "image/png", screen); !errors.Is(err, context.Canceled) {
		t.Fatalf("asset validation ignored cancellation: %v", err)
	}
}

func TestVectorLargerThanTheScreenBoxIsRasterisedWithinIt(t *testing.T) {
	engine, err := aster.New(aster.WithMemoryLimit(renderMemory))
	require.NoError(t, err)
	defer func() { _ = engine.Close() }()
	// A vector within the 2560×1440 box keeps its own size. A larger one is rasterised once, at the largest scale at which
	// its own size fits the box, and keeps its own size for the crop a board saved. The cases: tall, narrow, flat and long
	// ones, one a pixel over, one above the rasterizer's 16,777,216-pixel limit and one above its 32,767-pixel side at its
	// own size, sizes by the viewBox alone, as a percentage of it and in other units, a fractional size, and sides whose
	// scaled size float error would round up past the box.
	for root, want := range map[string][2]image.Point{ // its own size, its raster's
		`width="3200" height="1800"`: {{3200, 1800}, {2560, 1440}}, `width="1" height="10000"`: {{1, 10000}, {1, 1440}},
		`width="333" height="5000"`: {{333, 5000}, {96, 1440}}, `width="9000" height="7"`: {{9000, 7}, {2560, 2}},
		`width="2561" height="1441"`: {{2561, 1441}, {2560, 1440}}, `width="6000" height="4000"`: {{6000, 4000}, {2160, 1440}},
		`width="48000" height="1000"`: {{48000, 1000}, {2560, 54}}, `width="530000" height="100"`: {{530000, 100}, {2560, 1}},
		`viewBox="0 0 6000 4000"`: {{6000, 4000}, {2160, 1440}}, `width="50%" height="100%" viewBox="0,0,8000,2000"`: {{4000, 2000}, {2560, 1280}},
		`width="40in" height="10in"`: {{3840, 960}, {2560, 640}}, `width="200em" height="100em"`: {{3200, 1600}, {2560, 1280}},
		`width="300mm" height="200mm"`: {{1134, 756}, {1134, 756}}, `width="2560" height="1440"`: {{2560, 1440}, {2560, 1440}},
		`width="4199.9" height="1528"`: {{4200, 1528}, {2560, 932}}, `width="4200" height="2362"`: {{4200, 2362}, {2560, 1440}},
		`width="3664" height="2062"`: {{3664, 2062}, {2559, 1440}},
	} {
		svg := `<svg xmlns="http://www.w3.org/2000/svg" ` + root + `><rect width="100%" height="100%" fill="#0000ff"/></svg>`
		raster, size, err := normalizeAsset(t.Context(), engine, "image/svg+xml", []byte(svg))
		require.NoError(t, err, root)
		cfg, err := png.DecodeConfig(bytes.NewReader(raster))
		require.NoError(t, err, root)
		require.Equal(t, want, [2]image.Point{size, image.Pt(cfg.Width, cfg.Height)}, root)
	}
}

// TestSVGSizeIsTheRasterizersOwn: the size read from a vector's root before any render is the size the rasterizer gives it at
// scale 1, for each unit, a percentage, the viewBox alone, a fractional size and the number forms. So a rasterizer update
// that reads sizes differently fails here instead of letting the copy drift.
func TestSVGSizeIsTheRasterizersOwn(t *testing.T) {
	engine, err := aster.New(aster.WithMemoryLimit(renderMemory))
	require.NoError(t, err)
	defer func() { _ = engine.Close() }()
	for _, root := range []string{
		`width="120" height="80"`, `width="120px" height="80px"`, `width="90pt" height="60pt"`, `width="7pc" height="5pc"`,
		`width="30mm" height="20mm"`, `width="3cm" height="2cm"`, `width="1.5in" height="1in"`, `width="12em" height="8em"`,
		`width="12ex" height="8ex"`, `width="50%" height="25%" viewBox="0 0 400 300"`, `viewBox="10,10,320,200"`,
		`width="419.9" height="152.8"`, `width="1.2e2" height="+8E1"`, `width=" 120 " height="80" viewBox="0 0 1 1"`,
		`width="120furlong" height="80"`,
	} {
		svg := `<svg xmlns="http://www.w3.org/2000/svg" ` + root + `><rect width="100%" height="100%" fill="#0000ff"/></svg>`
		size, ok := svgSize(svg)
		require.True(t, ok, root)
		raster, err := engine.SVGToPNG(svg)
		require.NoError(t, err, root)
		cfg, err := png.DecodeConfig(bytes.NewReader(raster))
		require.NoError(t, err, root)
		require.Equal(t, image.Pt(cfg.Width, cfg.Height), size, root)
	}
}

// TestCroppedFractionalVectorRendersInPreviewAndPDF: a crop lives in the image's saved natural coordinates, and a vector's raster
// is only pixels at the scale chosen for it. A cropped vector of fractional size (4199.9×1528, saved with a natural size of
// 4200×1528) is rasterised smaller than that, rounded side by side, and the preview and the signing PDF both draw it. A crop
// saved against other proportions is still refused for signing.
func TestCroppedFractionalVectorRendersInPreviewAndPDF(t *testing.T) {
	scene := func(naturalHeight float64) *yjs.Doc {
		doc := yjs.NewDoc("cropped-fractional-vector")
		t.Cleanup(doc.Destroy)
		doc.GetMap("files").Set("0", "0")
		addRenderElement(doc, map[string]any{
			"id": "0", "index": "a0", "type": "image", "fileId": "0", "width": 150., "height": 100., "opacity": 100.,
			"strokeColor": "transparent", "backgroundColor": "transparent", "scale": yjs.ArrayAny{1., 1.},
			"crop": yjs.MakeObject("x", 0., "y", 0., "width", 1500., "height", 1000., "naturalWidth", 4200., "naturalHeight", naturalHeight),
		})
		return doc
	}
	load := func(context.Context, string, image.Point, int64) (string, []byte, error) {
		return "image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="4199.9" height="1528"><rect width="100%" height="100%" fill="#0000ff"/></svg>`), nil
	}
	_, err := RenderPDF(t.Context(), scene(1528), load)
	require.NoError(t, err, "the signing PDF draws the cropped vector")
	_, err = RenderPreview(t.Context(), scene(1528), nil, load, func(err error) { t.Errorf("the preview marked the cropped vector: %v", err) })
	require.NoError(t, err)
	_, err = RenderPDF(t.Context(), scene(3000), load)
	require.ErrorIs(t, err, ErrInvalidScene, "a crop saved against other proportions is refused")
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
		{"dimensions of vector changed", map[string]any{"crop": yjs.MakeObject("x", 1., "y", 0., "width", 2., "height", 2., "naturalWidth", 8., "naturalHeight", 4.)}, square(4)},
		{"proportions of vector changed", map[string]any{"crop": yjs.MakeObject("x", 1., "y", 0., "width", 2., "height", 2., "naturalWidth", 20., "naturalHeight", 16.)}, square(16)},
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
		want, pixels, err := normalizeRaster(t.Context(), "image/avif", source, screenPixels)
		if err != nil {
			t.Fatal(err)
		}
		// Change only the major brand, retaining the AVIF compatible brand.
		copy(source[8:12], "mif1")
		got, actual, err := normalizeRaster(t.Context(), "image/avif", source, screenPixels)
		if err != nil || !bytes.Equal(got, want) || actual != pixels {
			t.Fatalf("valid compatible-brand AVIF did not preserve its output: %v", err)
		}
		return
	}
	t.Fatal("no AVIF asset in the browser corpus")
}
