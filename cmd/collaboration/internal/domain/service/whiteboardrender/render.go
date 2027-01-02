// Package whiteboardrender derives full-board images from a saved Excalidraw
// Y.Doc. The projection and paint path never join a room or modify source data.
package whiteboardrender

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"

	yjs "github.com/antst/go-yjs/crdt"
	"github.com/gen2brain/gav1d/avif"
	"github.com/mgilbir/aster"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

const (
	// An OOM would terminate the collaboration pod, disconnecting all live editors. The loader reads each raster image as a
	// cached size level no larger than the screen box, which the file service makes for every image type it accepts, or as
	// stored when it is already within its level. The decoder takes no stored image with more pixels than a screen copy: it
	// would be an original the file service did not scale (#245). Allow up to 16 MiB of compressed input per decoder. A
	// vector keeps its own path: rasterised at its own size, up to 16 megapixels, and fitted to the preview's width.
	maxSourceBytes  = 16 << 20
	maxSourcePixels = 16 << 20
	// The heaviest acceptance boards exceed 96 MiB of Aster allocations.
	// At 128 MiB per render the four boards peaked at 663 MiB RSS together.
	// Match Aster's derived limits while preparing images and constructing SVG.
	renderMemory     = 128 << 20
	maxPreparedBytes = renderMemory / 2
	maxPaintBytes    = renderMemory / 4 // Aster applies this same byte allowance to SVG input.
	// Deleted elements are history and never drawn. During decode and render, four
	// parallel renders of 15,000 live elements measured 0.80-1.07 GB, of 10,000 0.55-0.75 GB.
	maxLiveElements = 10000
)

// AssetLoader reads one saved opaque locator up to the supplied byte limit; need is the pixel size the whole image is drawn at
// on the output, for the loader to read the smallest cached size level that covers it.
type AssetLoader func(ctx context.Context, locator string, need image.Point, maxBytes int64) (mime string, contents []byte, err error)

const ErrInvalidScene = logging.Diagnostic("saved whiteboard cannot be rendered")

// Render fits the complete saved scene to one 1800×720 PNG. The
// loader receives only references from the saved files root; it remains the
// caller's job to enforce storage ownership and never resolve arbitrary URLs.
func Render(ctx context.Context, doc *yjs.Doc, load AssetLoader) ([]byte, error) {
	return RenderCrop(ctx, doc, nil, load)
}

// Crop uses pixels from the editor's padded Excalidraw export.
type Crop struct{ X, Y, Width, Height float64 }

// RenderCrop applies a valid manual crop or fits the whole board when it is outside the saved export.
func RenderCrop(ctx context.Context, doc *yjs.Doc, crop *Crop, load AssetLoader) ([]byte, error) {
	return render(ctx, doc, crop, load, previewSize, nil)
}

// RenderPreview keeps valid elements and reports the reason for each degradation.
func RenderPreview(ctx context.Context, doc *yjs.Doc, crop *Crop, load AssetLoader, report func(error)) ([]byte, error) {
	return render(ctx, doc, crop, load, previewSize, report)
}

// The preview is the card's 1800×720 banner, whatever the board's shape.
const sceneWidth, sceneHeight = 1800, 720

func previewSize(float64, float64) (int, int) { return sceneWidth, sceneHeight }

// render draws the scene at the pixel size output gives for the shown view's width and height in scene units.
func render(ctx context.Context, doc *yjs.Doc, crop *Crop, load AssetLoader, output func(float64, float64) (int, int), report func(error)) (out []byte, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			out, err = nil, renderPanic(recovered)
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	items := savedElements(doc, report)
	assets := assetImages{locations: doc.GetMap("files"), load: load, images: make(map[string]preparedAsset), loader: make(boardImages)}
	// Aster requires a positive pixel-work limit. Use its maximum and let the caller set the deadline.
	opts := []aster.Option{aster.WithMemoryLimit(renderMemory), aster.WithPixelWorkLimit(math.MaxInt), aster.WithTimeout(0), aster.WithLoader(assets.loader)}
	engine, err := aster.New(append(opts, fontOptions(items)...)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = engine.Close() }()
	assets.engine = engine
	return rasterizeScene(ctx, doc, items, engine, crop, assets, output, report)
}

func rasterizeScene(ctx context.Context, doc *yjs.Doc, items []savedElement, engine *aster.Converter, crop *Crop, assets assetImages, output func(float64, float64) (int, int), report func(error)) ([]byte, error) {
	frames, labels := structuralElements(items)
	ids, err := sceneElementIDs(items, labels, report)
	if err != nil {
		return nil, err
	}
	left, top, w, h := view(items, frames, labels, ids)
	if math.IsNaN(left) || math.IsNaN(top) || math.IsInf(left, 0) || math.IsInf(top, 0) || w <= 0 || h <= 0 {
		return nil, logging.Diagnostic("invalid whiteboard bounds").Annotate(ErrInvalidScene)
	}
	background, exists := doc.GetMap("appState").Get("viewBackgroundColor").(string)
	if !exists {
		background = "#ffffff"
	} else if !paintColor.MatchString(background) {
		err := logging.Diagnostic("invalid whiteboard background color").Annotate(ErrInvalidScene)
		if report == nil {
			return nil, err
		}
		report(err)
		background = "#ffffff"
	}
	p := scenePainter{
		background: background, frames: frames, labels: labels, ids: ids,
		assets: assets, report: report,
	}
	x, y, viewportWidth, viewportHeight := left, top, float64(w), float64(h)
	cropped, ok := cropViewport(crop, left, top, w, h)
	if ok {
		x, y, viewportWidth, viewportHeight = cropped.X, cropped.Y, cropped.Width, cropped.Height
		p.svg.writef(`<rect x="%g" y="%g" width="%g" height="%g" fill="#ffffff"/>`, x, y, viewportWidth, viewportHeight)
		p.svg.writef(`<clipPath id="export"><rect x="%g" y="%g" width="%d" height="%d"/></clipPath><g clip-path="url(#export)">`, left, top, w, h)
	}
	width, height := output(viewportWidth, viewportHeight)
	// The viewBox meets the output: one scene unit is drawn at this many output pixels.
	p.assets.needs = imageNeeds(items, assets.locations, min(float64(width)/viewportWidth, float64(height)/viewportHeight))
	p.svg.writef(`<rect x="%g" y="%g" width="%d" height="%d" fill="%s"/>`, left, top, w, h, background)
	if err := p.paint(ctx, items); err != nil {
		return nil, err
	}
	var cropEnd string
	if ok {
		cropEnd = "</g>"
	}
	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="%g %g %g %g">%s%s</svg>`,
		width, height, x, y, viewportWidth, viewportHeight, p.svg.String(), cropEnd)
	rendered, err := engine.SVGToPNG(svg, aster.WithContext(ctx))
	if errors.Is(err, aster.ErrLimit) {
		return nil, logging.Diagnostic(fmt.Sprintf("whiteboard raster exceeds renderMemory %d bytes", renderMemory)).Wrap(errors.Join(ErrInvalidScene, err))
	}
	return rendered, logging.Diagnostic("rasterize whiteboard SVG").Wrap(err)
}

type scenePainter struct {
	background     string
	frames, labels map[string]savedElement
	ids            map[string]bool
	assets         assetImages
	svg            paintBuffer
	report         func(error)
}

func (p *scenePainter) paint(ctx context.Context, items []savedElement) error {
	// The editor's inert embed pass is above ordinary elements. Retain saved
	// fractional ordering within each pass.
	slices.SortStableFunc(items, func(a, b savedElement) int {
		switch {
		case isEmbed(a) == isEmbed(b):
			return 0
		case isEmbed(a):
			return 1
		default:
			return -1
		}
	})
	for i, e := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if p.ids[e.ContainerID] {
			continue
		}
		start := p.svg.Len()
		err := p.paintClipped(ctx, i, e, false)
		if err != nil {
			if p.report == nil || !errors.Is(err, ErrInvalidScene) || ctx.Err() != nil {
				return err
			}
			p.svg.Truncate(start)
			p.report(err)
			if e.Type == "image" {
				if err := p.paintClipped(ctx, i, e, true); err != nil {
					p.svg.Truncate(start)
				}
			}
		}
	}
	return nil
}

func (p *scenePainter) paintClipped(ctx context.Context, i int, e savedElement, placeholder bool) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = renderPanic(recovered)
		}
	}()
	clipped := beginFrameClip(&p.svg, i, e, p.frames)
	alpha := 1.0
	if frame, ok := p.frames[e.FrameID]; ok {
		alpha = frame.Opacity / 100
	}
	if placeholder {
		e.Opacity *= alpha
		e.Scale = [2]float64{1, 1}
		paintImage(&p.svg, i, e, preparedAsset{})
	} else if err := p.paintElement(ctx, i, e, alpha); err != nil {
		return err
	}
	if clipped {
		p.svg.writeString("</g>")
	}
	return nil
}

// Leave space for the outer SVG wrapper and crop clip terminator.
const paintCapacity = maxPaintBytes - 512

type paintBuffer struct{ data []byte }

func (p *paintBuffer) Len() int       { return len(p.data) }
func (p *paintBuffer) String() string { return string(p.data) }
func (p *paintBuffer) Truncate(n int) { p.data = p.data[:n] }

func (p *paintBuffer) require(n float64) {
	if n > float64(paintCapacity-p.Len()) {
		panic(logging.Diagnostic(fmt.Sprintf("saved whiteboard exceeds paint bound: %d bytes built and %.0f more needed, paintCapacity %d",
			p.Len(), n, paintCapacity)))
	}
}

func (p *paintBuffer) grow(n int) {
	p.require(float64(n))
	if need := len(p.data) + n; need > cap(p.data) {
		p.data = append(make([]byte, 0, min(paintCapacity, max(need, 2*cap(p.data)))), p.data...)
	}
}

func (p *paintBuffer) Write(b []byte) (int, error) {
	p.grow(len(b))
	p.data = append(p.data, b...)
	return len(b), nil
}

func (p *paintBuffer) writeString(s string) {
	p.grow(len(s))
	p.data = append(p.data, s...)
}

func (p *paintBuffer) writef(format string, args ...any) {
	_, err := fmt.Fprintf(p, format, args...)
	must(err)
}

func renderPanic(value any) error {
	reason, ok := value.(logging.Diagnostic)
	if !ok {
		reason = "unexpected whiteboard renderer panic"
	}
	// The message contains a static call site, never the panic value or any scene data.
	var pcs [1]uintptr
	n := runtime.Callers(4, pcs[:])
	frame, _ := runtime.CallersFrames(pcs[:n]).Next()
	return logging.Diagnostic(fmt.Sprintf("%s (%s:%d)", reason, filepath.Base(frame.File), frame.Line)).Annotate(ErrInvalidScene)
}

func (p *scenePainter) paintElement(ctx context.Context, i int, e savedElement, alpha float64) error {
	e.Opacity *= alpha
	label := p.labels[e.ID]
	label.Opacity *= alpha
	switch e.Type {
	case "image":
		image, err := p.assets.get(ctx, e.FileID)
		if err != nil {
			return err
		}
		paintImage(&p.svg, i, e, image)
	case "text":
		paintText(&p.svg, e)
	case "frame", "magicframe":
		paintFrame(&p.svg, e)
	case "embeddable", "iframe":
		paintEmbed(&p.svg, e)
	case "arrow", "line":
		paintLinear(&p.svg, i, e, label, p.background)
	case "freedraw":
		paintFreehand(&p.svg, e)
	case "rectangle", "ellipse", "diamond":
		paintShape(&p.svg, e)
		if label.ID != "" {
			paintText(&p.svg, label)
		}
	default:
		return logging.Diagnostic("unsupported saved whiteboard element").Annotate(ErrInvalidScene)
	}
	return nil
}

// Aster may request a synthetic name more than once, but it can only read the prepared
// bytes from this render. The loader never interprets saved data as a path or URL.
type boardImages map[string][]byte

func (b boardImages) Sanitize(_ context.Context, key string) (string, error) {
	if _, ok := b[key]; !ok {
		return "", logging.Diagnostic("unknown prepared whiteboard image")
	}
	return key, nil
}

func (b boardImages) Load(_ context.Context, key string) ([]byte, error) {
	return b[key], nil
}

type preparedAsset struct {
	key    string
	size   image.Point
	vector bool
	err    error
}

type assetImages struct {
	locations *yjs.YMap
	engine    *aster.Converter
	load      AssetLoader
	needs     map[string]image.Point
	images    map[string]preparedAsset
	loader    boardImages
	bytes     int
}

// imageNeeds is the pixel size each saved image locator is drawn at on the output, the largest over its elements: the element's
// box at scale output pixels per scene unit, widened to the whole image where a crop shows part of it.
func imageNeeds(items []savedElement, locations *yjs.YMap, scale float64) map[string]image.Point {
	// Whole pixels, rounded up; a saved value outside the plane's range is left to the painter to refuse.
	pixels := func(length float64) int {
		if !(length*scale > 0) {
			return 0
		}
		return int(math.Ceil(min(length*scale, 1e7)))
	}
	needs := make(map[string]image.Point)
	for _, e := range items {
		locator, ok := locations.Get(e.FileID).(string)
		if e.Type != "image" || !ok {
			continue
		}
		width, height := e.Width, e.Height
		if c := e.Crop; c != nil && c.Width > 0 && c.Height > 0 {
			width, height = c.NaturalWidth*e.Width/c.Width, c.NaturalHeight*e.Height/c.Height
		}
		need := needs[locator]
		needs[locator] = image.Pt(max(need.X, pixels(width)), max(need.Y, pixels(height)))
	}
	return needs
}

func (a *assetImages) get(ctx context.Context, id string) (preparedAsset, error) {
	locator, ok := a.locations.Get(id).(string)
	if !ok || locator == "" || a.load == nil {
		return preparedAsset{}, logging.Diagnostic("saved whiteboard has no usable asset locator").Annotate(ErrInvalidScene)
	}
	if cached, ok := a.images[locator]; ok {
		return cached, cached.err
	}
	mime, raw, err := a.load(ctx, locator, a.needs[locator], maxSourceBytes)
	if err == nil && len(raw) == 0 {
		err = logging.Diagnostic(fmt.Sprintf("whiteboard asset %s is empty", id)).Annotate(ErrInvalidScene)
	}
	if err == nil && len(raw) > maxSourceBytes {
		err = logging.Diagnostic(fmt.Sprintf("whiteboard asset %s of %d bytes exceeds maxSourceBytes %d",
			id, len(raw), maxSourceBytes)).Annotate(ErrInvalidScene)
	}
	if err != nil {
		if errors.Is(err, ErrInvalidScene) { // unreadable for every placement of the locator; cancellation and transport errors are not kept
			a.images[locator] = preparedAsset{err: err}
		}
		return preparedAsset{}, err
	}
	data, size, err := normalizeAsset(ctx, a.engine, mime, raw)
	if err == nil && len(data) > maxPreparedBytes-a.bytes {
		err = logging.Diagnostic(fmt.Sprintf("whiteboard asset %s: prepared images would take %d bytes, over maxPreparedBytes %d",
			id, a.bytes+len(data), maxPreparedBytes)).Annotate(ErrInvalidScene)
	}
	result := preparedAsset{size: size, vector: mime == "image/svg+xml", err: err}
	if err == nil {
		result.key = "image-" + strconv.Itoa(len(a.loader))
		a.loader[result.key] = data
		a.bytes += len(data)
	}
	a.images[locator] = result
	return result, err
}

func normalizeAsset(ctx context.Context, engine *aster.Converter, mime string, raw []byte) ([]byte, image.Point, error) {
	if err := ctx.Err(); err != nil {
		return nil, image.Point{}, err
	}
	maxPixels, fit := screenPixels, 0
	if mime == "image/svg+xml" {
		if err := checkAssetSVG(string(raw)); err != nil {
			return nil, image.Point{}, logging.Diagnostic("validate stored SVG image").Wrap(errors.Join(ErrInvalidScene, err))
		}
		output, err := engine.SVGToPNG(string(raw), aster.WithContext(ctx))
		if err != nil {
			if ctx.Err() != nil {
				return nil, image.Point{}, ctx.Err()
			}
			return nil, image.Point{}, logging.Diagnostic("rasterize stored SVG image").Wrap(errors.Join(ErrInvalidScene, err))
		}
		raw, mime = output, "image/png"
		maxPixels, fit = maxSourcePixels, sceneWidth
	}
	return normalizeRaster(ctx, mime, raw, maxPixels, fit)
}

// normalizeRaster decodes a raster of at most maxPixels pixels into the PNG the scene embeds, fitted to fit pixels on its
// longer side when fit is set.
func normalizeRaster(ctx context.Context, mime string, raw []byte, maxPixels, fit int) ([]byte, image.Point, error) {
	var cfg image.Config
	var err error
	if mime == "image/avif" {
		cfg, err = avif.DecodeConfig(bytes.NewReader(raw))
	} else {
		var format string
		cfg, format, err = image.DecodeConfig(bytes.NewReader(raw))
		if err == nil && "image/"+format != mime {
			return nil, image.Point{}, logging.Diagnostic("stored asset does not match declared image MIME").Annotate(ErrInvalidScene)
		}
	}
	if err != nil {
		return nil, image.Point{}, logging.Diagnostic("decode stored image header").Wrap(errors.Join(ErrInvalidScene, err))
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, image.Point{}, logging.Diagnostic(fmt.Sprintf("stored image header has a %dx%d size", cfg.Width, cfg.Height)).Annotate(ErrInvalidScene)
	}
	if cfg.Width > maxPixels/cfg.Height {
		return nil, image.Point{}, logging.Diagnostic(fmt.Sprintf("stored image of %dx%d pixels exceeds its decode bound of %d pixels",
			cfg.Width, cfg.Height, maxPixels)).Annotate(ErrInvalidScene)
	}
	var decoded image.Image
	if mime == "image/avif" {
		decoded, err = avif.Decode(bytes.NewReader(raw), avif.Options{AutoRotate: true, FrameSizeLimit: maxPixels})
	} else {
		decoded, _, err = image.Decode(bytes.NewReader(raw))
	}
	if err != nil {
		return nil, image.Point{}, logging.Diagnostic("decode stored image pixels").Wrap(errors.Join(ErrInvalidScene, err))
	}
	size := decoded.Bounds().Size()
	if scale := float64(fit) / float64(max(size.X, size.Y)); fit > 0 && scale < 1 {
		scaled := image.NewRGBA(image.Rect(0, 0, max(1, int(math.Round(float64(size.X)*scale))), max(1, int(math.Round(float64(size.Y)*scale)))))
		draw.ApproxBiLinear.Scale(scaled, scaled.Bounds(), decoded, decoded.Bounds(), draw.Src, nil)
		decoded = scaled
	}
	if err := ctx.Err(); err != nil {
		return nil, image.Point{}, err
	}
	var pngData bytes.Buffer
	err = (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&pngData, decoded)
	return pngData.Bytes(), size, err
}

// A size level's copy has at most the screen box's pixels, in either orientation.
var (
	screenLevel, _ = app.ImageSizeLevel("screen")
	screenPixels   = screenLevel.Width * screenLevel.Height
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}
