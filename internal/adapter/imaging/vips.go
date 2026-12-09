//go:build vips

package imaging

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"math"
	"sync"

	"github.com/davidbyttow/govips/v2/vips"
	"go.uber.org/zap"
	"golang.org/x/image/bmp"
	"golang.org/x/image/draw"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

type Processor struct{ pixelBudget int64 }

var nativeOnce sync.Once
var nativeError error

func New(ctx context.Context, logger *zap.Logger, cfg config.FileImaging) (*Processor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	nativeOnce.Do(func() {
		vips.LoggingSettings(func(domain string, level vips.LogLevel, message string) {
			fields := []zap.Field{zap.String("domain", domain), zap.Int("level", int(level)), zap.String("detail", message)}
			if level == vips.LogLevelError || level == vips.LogLevelCritical {
				logger.Error("image processor message", fields...)
			} else {
				logger.Warn("image processor message", fields...)
			}
		}, vips.LogLevelWarning)
		nativeError = vips.Startup(nil)
	})
	if nativeError != nil {
		return nil, fmt.Errorf("initialize file imaging: %w", nativeError)
	}
	if cfg.DiscThreshold > 0 {
		vips.SetStreamDiscThreshold(cfg.DiscThreshold)
	}
	if cfg.PipeReadLimit > 0 {
		vips.SetPipeReadLimit(cfg.PipeReadLimit)
	}
	vips.SetStreamScratchDir(cfg.ScratchDir)
	return &Processor{pixelBudget: cfg.PixelBudget}, nil
}

func (p *Processor) Process(ctx context.Context, src io.Reader, dst io.Writer, mime string) (app.ImageResult, error) {
	seeker, _ := src.(io.ReadSeeker) // a staged HEIC/HEIF: libheif reads to the end, then seeks back
	image, err := p.loadImage(ctx, src, seeker)
	if err != nil {
		return app.ImageResult{}, err
	}
	defer image.Close()
	if err := image.AutoRotate(); err != nil {
		return app.ImageResult{}, fmt.Errorf("rotate image: %w", err)
	}
	if err := image.RemoveMetadata(); err != nil {
		return app.ImageResult{}, fmt.Errorf("strip image metadata: %w", err)
	}
	format := vips.ImageTypeJPEG
	result := app.ImageResult{MIME: "image/jpeg", Width: image.Width(), Height: image.Height()}
	export := &vips.ExportParams{Quality: 82, Interlaced: false}
	switch mime {
	case "image/png":
		format, result.MIME = vips.ImageTypePNG, "image/png"
		export = &vips.ExportParams{Compression: 6}
	case "image/webp":
		format, result.MIME = vips.ImageTypeWEBP, "image/webp"
	}
	if err := image.SaveToWriter(dst, format, export); err != nil {
		return app.ImageResult{}, fmt.Errorf("encode image: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return app.ImageResult{}, err
	}
	return result, nil
}

func (p *Processor) loadImage(ctx context.Context, src io.Reader, seeker io.ReadSeeker) (*vips.ImageRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reader := bufio.NewReaderSize(src, 64<<10)
	orientation, err := p.probe(reader)
	if err != nil {
		return nil, err
	}
	var input io.Reader = reader
	if seeker != nil {
		if _, err := seeker.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		input = seeker
	}
	params := vips.NewImportParams()
	if orientation >= 0 && orientation <= 2 {
		params.Access.Set(vips.AccessSequential)
	}
	image, err := vips.LoadImageFromReader(input, params)
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}
	if err := p.checkPixels(image.Width(), image.Height()); err != nil {
		image.Close()
		return nil, err
	}
	return image, nil
}

func (p *Processor) Thumbnail(ctx context.Context, src io.Reader, dst io.Writer, width, height int, crop bool) error {
	if err := p.checkPixels(width, height); err != nil {
		return err
	}
	image, err := p.loadImage(ctx, src, nil)
	if err != nil {
		return err
	}
	defer image.Close()
	placement := vips.InterestingNone
	if crop {
		placement = vips.InterestingCentre
	}
	if err := image.ThumbnailWithSize(width, height, placement, vips.SizeDown); err != nil {
		return fmt.Errorf("resize thumbnail: %w", err)
	}
	if err := image.RemoveMetadata(); err != nil {
		return fmt.Errorf("strip thumbnail metadata: %w", err)
	}
	if err := image.SaveToWriter(dst, vips.ImageTypePNG, &vips.ExportParams{Compression: 6}); err != nil {
		return fmt.Errorf("encode thumbnail: %w", err)
	}
	return ctx.Err()
}

// FlattenedJPEG is an image as a memo's PDF embeds it, legacy's one sharp pipeline (memo.pdf.image.resolver.ts:61-74) as one libvips
// chain: decoded from any format libvips reads, turned upright by its EXIF orientation and fitted inside edge x edge without enlarging
// in one thumbnail pass, converted to sRGB through its ICC profile, flattened on white and written as JPEG at the given quality.
func (p *Processor) FlattenedJPEG(ctx context.Context, src []byte, edge, quality int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	image, err := vips.NewThumbnailWithSizeFromBuffer(src, edge, edge, vips.InterestingNone, vips.SizeDown)
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}
	defer image.Close()
	if image.HasICCProfile() {
		err = image.TransformICCProfile(vips.SRGBIEC6196621ICCProfilePath)
	}
	if err == nil {
		err = image.ToColorSpace(vips.InterpretationSRGB)
	}
	if err == nil && image.HasAlpha() {
		err = image.Flatten(&vips.Color{R: 255, G: 255, B: 255})
	}
	var jpeg []byte
	if err == nil {
		jpeg, _, err = image.ExportJpeg(&vips.JpegExportParams{Quality: quality, StripMetadata: true})
	}
	return jpeg, err
}

func (p *Processor) probe(reader *bufio.Reader) (int, error) {
	head, _ := reader.Peek(64 << 10)
	image, err := vips.NewImageFromBuffer(head)
	if err != nil {
		return -1, nil
	}
	defer image.Close()
	return image.Orientation(), p.checkPixels(image.Width(), image.Height())
}

func (p *Processor) checkPixels(width, height int) error {
	if width > 0 && height > 0 && int64(width) > p.pixelBudget/int64(height) {
		return fmt.Errorf("%w: %dx%d", app.ErrImagePixelBudget, width, height)
	}
	return nil
}

// MeasureDims derives from file-service's header-only MeasureDims and extractDims.
func (*Processor) MeasureDims(ctx context.Context, src io.Reader, _ string) (int, int, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	params := vips.NewImportParams()
	params.Access.Set(vips.AccessSequential)
	image, err := vips.LoadImageFromReader(src, params)
	if err != nil {
		return 0, 0, fmt.Errorf("vips load: %w", err)
	}
	defer image.Close()
	width, height := image.Width(), image.Height()
	if width < 1 || height < 1 {
		return 0, 0, fmt.Errorf("degenerate image dimensions")
	}
	switch image.Orientation() {
	case 5, 6, 7, 8:
		width, height = height, width
	}
	return width, height, ctx.Err()
}

func (p *Processor) Downscale(ctx context.Context, src io.Reader, dst io.Writer, mime string, level app.ImageLevel) (bool, error) {
	if mime == "image/bmp" {
		return p.downscaleBMP(ctx, src, dst, level)
	}
	params := vips.NewImportParams()
	params.NumPages.Set(-1) // Preserve all frames when the decoder supports animation.
	image, err := vips.LoadImageFromReader(src, params)
	if err != nil {
		return false, err
	}
	defer image.Close()
	width, height := image.Width(), image.PageHeight()
	if err := p.checkPixels(width, image.Height()); err != nil {
		return false, err
	}
	width, height, scaled := variantDimensions(width, height, level)
	if !scaled {
		return false, nil
	}
	if level.Pixels == 0 {
		width, height = level.Width, level.Height // vips fits the image inside the box itself
	}
	format := image.OriginalFormat()
	if err := image.ThumbnailWithSize(width, height, vips.InterestingNone, vips.SizeDown); err != nil {
		return false, err
	}
	encoded, metadata, err := image.ExportNative()
	if err != nil {
		return false, err
	}
	if metadata.Format != format {
		return false, fmt.Errorf("cannot encode image variant in its original %v format", format)
	}
	if _, err := dst.Write(encoded); err != nil {
		return false, err
	}
	return true, ctx.Err()
}

func variantDimensions(width, height int, level app.ImageLevel) (int, int, bool) {
	if level.Pixels == 0 { // a box: scale = min(1, X/w, Y/h)
		switch {
		case width <= level.Width && height <= level.Height:
			return width, height, false
		case width*level.Height >= height*level.Width:
			return level.Width, max(1, (height*level.Width+width/2)/width), true
		}
		return max(1, (width*level.Height+height/2)/height), level.Height, true
	}
	budget := level.Pixels
	scale := math.Sqrt(float64(budget) / (float64(width) * float64(height)))
	if scale >= 1 {
		return width, height, false
	}
	return min(budget, max(1, int(float64(width)*scale))), min(budget, max(1, int(float64(height)*scale))), true
}

func (p *Processor) downscaleBMP(ctx context.Context, src io.Reader, dst io.Writer, level app.ImageLevel) (bool, error) {
	// Keep just the headers read to check the dimensions before decoding the pixels.
	var header bytes.Buffer
	config, err := bmp.DecodeConfig(io.TeeReader(src, &header))
	if err != nil {
		return false, err
	}
	if err := p.checkPixels(config.Width, config.Height); err != nil {
		return false, err
	}
	width, height, scaled := variantDimensions(config.Width, config.Height, level)
	if !scaled {
		return false, nil
	}
	original, err := bmp.Decode(io.MultiReader(&header, src))
	if err != nil {
		return false, err
	}
	thumbnail := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.CatmullRom.Scale(thumbnail, thumbnail.Bounds(), original, original.Bounds(), draw.Src, nil)
	if err := jpeg.Encode(dst, thumbnail, nil); err != nil {
		return false, err
	}
	return true, ctx.Err()
}
