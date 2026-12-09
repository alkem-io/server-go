//go:build vips

package imaging_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/davidbyttow/govips/v2/vips"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/image/bmp"

	"github.com/alkem-io/server-go/internal/adapter/imaging"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

func TestNativeImagingRotatesAndProcessesHEICJXLPDF(t *testing.T) {
	processor, err := imaging.New(context.Background(), zap.NewNop(), config.FileImaging{PixelBudget: 100_000_000})
	require.NoError(t, err)
	for _, fixture := range []struct{ path, mime string }{
		{"testdata/jpg-orientation-6.jpg", "image/jpeg"},
		{"testdata/heic-orientation-6.heic", "image/heic"},
	} {
		t.Run(fixture.mime, func(t *testing.T) {
			input, readErr := os.ReadFile(fixture.path)
			require.NoError(t, readErr)
			original, loadErr := vips.NewImageFromBuffer(input)
			require.NoError(t, loadErr)
			if fixture.mime == "image/jpeg" {
				require.Equal(t, 6, original.Orientation())
			}
			require.NoError(t, original.AutoRotate())
			width, height := original.Width(), original.Height()
			measuredWidth, measuredHeight, measureErr := processor.MeasureDims(context.Background(), bytes.NewReader(input), fixture.mime)
			require.NoError(t, measureErr)
			require.Equal(t, width, measuredWidth)
			require.Equal(t, height, measuredHeight)
			original.Close()
			var output bytes.Buffer
			result, processErr := processor.Process(context.Background(), bytes.NewReader(input), &output, fixture.mime)
			require.NoError(t, processErr)
			require.Equal(t, width, result.Width)
			require.Equal(t, height, result.Height)
			decoded, decodeErr := jpeg.DecodeConfig(bytes.NewReader(output.Bytes()))
			require.NoError(t, decodeErr)
			require.Equal(t, width, decoded.Width)
			require.Equal(t, height, decoded.Height)
			clean, cleanErr := vips.NewImageFromBuffer(output.Bytes())
			require.NoError(t, cleanErr)
			require.LessOrEqual(t, clean.Orientation(), 1)
			clean.Close()
		})
	}
	jpegBytes, err := os.ReadFile("testdata/jpg-orientation-6.jpg")
	require.NoError(t, err)
	source, err := vips.NewImageFromBuffer(jpegBytes)
	require.NoError(t, err)
	jxl, _, err := source.ExportJxl(vips.NewJxlExportParams())
	require.NoError(t, err)
	source.Close()
	for _, input := range []struct {
		mime string
		data []byte
	}{
		{"image/jxl", jxl}, {"application/pdf", minimalPDF()},
	} {
		var output bytes.Buffer
		result, processErr := processor.Process(context.Background(), bytes.NewReader(input.data), &output, input.mime)
		require.NoError(t, processErr, input.mime)
		require.Positive(t, result.Width)
		require.Positive(t, result.Height)
		_, decodeErr := jpeg.DecodeConfig(bytes.NewReader(output.Bytes()))
		require.NoError(t, decodeErr)
	}
	var malformed bytes.Buffer
	_, err = processor.Process(context.Background(), bytes.NewBufferString("not an image"), &malformed, "image/heic")
	require.Error(t, err)
	require.Zero(t, malformed.Len())
}

func TestProcessKeepsTransparentWebP(t *testing.T) {
	processor, err := imaging.New(t.Context(), zap.NewNop(), config.FileImaging{PixelBudget: 100_000_000})
	require.NoError(t, err)
	var source bytes.Buffer
	require.NoError(t, png.Encode(&source, image.NewNRGBA(image.Rect(0, 0, 40, 30))))
	transparent, err := vips.NewImageFromBuffer(source.Bytes())
	require.NoError(t, err)
	defer transparent.Close()
	var upload, normalized bytes.Buffer
	require.NoError(t, transparent.SaveToWriter(&upload, vips.ImageTypeWEBP, nil))
	result, err := processor.Process(t.Context(), &upload, &normalized, "image/webp")
	require.NoError(t, err)
	require.Equal(t, app.ImageResult{MIME: "image/webp", Width: 40, Height: 30}, result)
	stored, err := vips.NewImageFromBuffer(normalized.Bytes())
	require.NoError(t, err)
	defer stored.Close()
	require.Equal(t, vips.ImageTypeWEBP, stored.Format())
	require.True(t, stored.HasAlpha())
}

func minimalPDF() []byte {
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 32 32] /Contents 4 0 R >>",
		"<< /Length 0 >>\nstream\nendstream",
	}
	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for i, object := range objects {
		offsets[i] = pdf.Len()
		fmt.Fprintf(&pdf, "%d 0 obj\n%s\nendobj\n", i+1, object)
	}
	xref := pdf.Len()
	fmt.Fprintf(&pdf, "xref\n0 5\n0000000000 65535 f \n")
	for _, offset := range offsets {
		fmt.Fprintf(&pdf, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&pdf, "trailer\n<< /Size 5 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
	return pdf.Bytes()
}

func TestNativeImagingPixelBudgetRejectsBeforeOutput(t *testing.T) {
	processor, err := imaging.New(context.Background(), zap.NewNop(), config.FileImaging{PixelBudget: 1})
	require.NoError(t, err)
	input, err := os.ReadFile("testdata/jpg-orientation-6.jpg")
	require.NoError(t, err)
	var output bytes.Buffer
	_, err = processor.Process(context.Background(), bytes.NewReader(input), &output, "image/jpeg")
	require.ErrorIs(t, err, app.ErrImagePixelBudget)
	require.Zero(t, output.Len())
}

func TestMatrixThumbnailScaleAndCrop(t *testing.T) {
	ctx := t.Context()
	processor, err := imaging.New(ctx, zap.NewNop(), config.FileImaging{PixelBudget: 10_000})
	require.NoError(t, err)
	var source bytes.Buffer
	require.NoError(t, png.Encode(&source, image.NewRGBA(image.Rect(0, 0, 80, 40))))
	for _, tt := range []struct {
		name   string
		crop   bool
		height int
	}{
		{name: "scale", height: 10},
		{name: "crop", crop: true, height: 20},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var result bytes.Buffer
			require.NoError(t, processor.Thumbnail(t.Context(), bytes.NewReader(source.Bytes()), &result, 20, 20, tt.crop))
			dimensions, err := png.DecodeConfig(&result)
			require.NoError(t, err)
			require.Equal(t, 20, dimensions.Width)
			require.Equal(t, tt.height, dimensions.Height)
		})
	}
}

func TestMatrixThumbnailRefusesOversizedOrUnavailableImages(t *testing.T) {
	ctx := t.Context()
	processor, err := imaging.New(ctx, zap.NewNop(), config.FileImaging{PixelBudget: 1_000})
	require.NoError(t, err)
	var source, output bytes.Buffer
	require.NoError(t, png.Encode(&source, image.NewRGBA(image.Rect(0, 0, 80, 40))))
	require.ErrorIs(t, processor.Thumbnail(ctx, bytes.NewReader(source.Bytes()), &output, 10, 10, false), app.ErrImagePixelBudget)
	require.ErrorIs(t, processor.Thumbnail(ctx, bytes.NewReader(source.Bytes()), &output, 32, 32, false), app.ErrImagePixelBudget)
	require.ErrorContains(t, processor.Thumbnail(ctx, strings.NewReader("missing PNG bytes"), &output, 10, 10, false), "decode image")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, processor.Thumbnail(cancelled, &source, &output, 10, 10, false), context.Canceled)
	require.Empty(t, output.Bytes())

	source.Reset()
	require.NoError(t, png.Encode(&source, image.NewRGBA(image.Rect(0, 0, 30, 30))))
	require.ErrorContains(t, processor.Thumbnail(ctx, &source, closedThumbnailWriter{}, 10, 10, false), "encode thumbnail")
}

func TestMatrixThumbnailChecksDimensionsBeyondProbeWindow(t *testing.T) {
	processor, err := imaging.New(t.Context(), zap.NewNop(), config.FileImaging{PixelBudget: 1_000})
	require.NoError(t, err)
	var original, source, output bytes.Buffer
	require.NoError(t, jpeg.Encode(&original, image.NewRGBA(image.Rect(0, 0, 80, 40)), nil))
	// Two legal APP2 segments put the JPEG dimensions beyond the 64 KiB probe window.
	source.Write(original.Bytes()[:2])
	const segmentLength = 40_000
	metadata := make([]byte, segmentLength)
	for range 2 {
		source.Write([]byte{0xff, 0xe2})
		source.Write(binary.BigEndian.AppendUint16(nil, segmentLength+2))
		source.Write(metadata)
	}
	source.Write(original.Bytes()[2:])
	require.ErrorIs(t, processor.Thumbnail(t.Context(), &source, &output, 10, 10, false), app.ErrImagePixelBudget)
	require.Empty(t, output.Bytes())
}

type closedThumbnailWriter struct{}

func (closedThumbnailWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestDownscalePreservesRasterFormatAndAnimation(t *testing.T) {
	ctx := t.Context()
	processor, err := imaging.New(ctx, zap.NewNop(), config.FileImaging{PixelBudget: 10_000_000})
	require.NoError(t, err)
	bounds := image.Rect(0, 0, 480, 320)
	var original bytes.Buffer
	require.NoError(t, png.Encode(&original, image.NewNRGBA(bounds)))
	decoded, err := vips.NewImageFromBuffer(original.Bytes())
	require.NoError(t, err)
	defer decoded.Close()
	palette := color.Palette{color.Transparent, color.White}
	first, second := image.NewPaletted(bounds, palette), image.NewPaletted(bounds, palette)
	for i := range second.Pix {
		second.Pix[i] = 1
	}
	var animation bytes.Buffer
	require.NoError(t, gif.EncodeAll(&animation, &gif.GIF{Image: []*image.Paletted{first, second}, Delay: []int{10, 20}}))
	for _, format := range []vips.ImageType{vips.ImageTypeJPEG, vips.ImageTypePNG, vips.ImageTypeWEBP, vips.ImageTypeGIF} {
		t.Run(fmt.Sprint(format), func(t *testing.T) {
			var input, output bytes.Buffer
			if format == vips.ImageTypeGIF {
				input.Write(animation.Bytes())
			} else {
				require.NoError(t, decoded.SaveToWriter(&input, format, nil))
			}
			changed, err := processor.Downscale(ctx, &input, &output, "", app.ImageLevel{Pixels: 104960})
			require.NoError(t, err)
			require.True(t, changed)
			params := vips.NewImportParams()
			params.NumPages.Set(-1)
			result, err := vips.LoadImageFromReader(&output, params)
			require.NoError(t, err)
			defer result.Close()
			require.Equal(t, format, result.OriginalFormat())
			require.LessOrEqual(t, result.Width()*result.PageHeight(), 104960)
			require.InDelta(t, 1.5, float64(result.Width())/float64(result.PageHeight()), 0.01)
			if format == vips.ImageTypeGIF {
				require.Equal(t, 2, result.Pages())
			}
			if format == vips.ImageTypePNG {
				require.True(t, result.HasAlpha())
			}
		})
	}
}

func TestDownscaleRefusesBadRastersAndPropagatesEncoderFailures(t *testing.T) {
	ctx := t.Context()
	var source, out bytes.Buffer
	require.NoError(t, png.Encode(&source, image.NewRGBA(image.Rect(0, 0, 80, 40))))
	tiny, err := imaging.New(ctx, zap.NewNop(), config.FileImaging{PixelBudget: 1})
	require.NoError(t, err)
	resized, err := tiny.Downscale(ctx, bytes.NewReader(source.Bytes()), &out, "image/png", app.ImageLevel{Pixels: 2000})
	require.ErrorIs(t, err, app.ErrImagePixelBudget)
	require.False(t, resized)
	require.Zero(t, out.Len())

	processor, err := imaging.New(ctx, zap.NewNop(), config.FileImaging{PixelBudget: 10_000})
	require.NoError(t, err)
	resized, err = processor.Downscale(ctx, strings.NewReader("not a raster"), &out, "image/png", app.ImageLevel{Pixels: 2000})
	require.Error(t, err)
	require.False(t, resized)
	resized, err = processor.Downscale(ctx, bytes.NewReader(source.Bytes()), closedThumbnailWriter{}, "image/png", app.ImageLevel{Pixels: 2000})
	require.Error(t, err)
	require.False(t, resized)

	var bitmap bytes.Buffer
	require.NoError(t, bmp.Encode(&bitmap, image.NewRGBA(image.Rect(0, 0, 80, 40))))
	resized, err = tiny.Downscale(ctx, bytes.NewReader(bitmap.Bytes()), &out, "image/bmp", app.ImageLevel{Pixels: 2000})
	require.ErrorIs(t, err, app.ErrImagePixelBudget)
	require.False(t, resized)
	for _, input := range [][]byte{nil, bitmap.Bytes()[:bitmap.Len()-1]} {
		resized, err = processor.Downscale(ctx, bytes.NewReader(input), &out, "image/bmp", app.ImageLevel{Pixels: 2000})
		require.Error(t, err)
		require.False(t, resized)
	}
	resized, err = processor.Downscale(ctx, bytes.NewReader(bitmap.Bytes()), closedThumbnailWriter{}, "image/bmp", app.ImageLevel{Pixels: 2000})
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.False(t, resized)
}

// TestFlattenedJPEGIsLegacysMemoImage: legacy's sharp pipeline for a memo's image (memo.pdf.image.resolver.ts:61-74) as one libvips
// chain: any format libvips reads (SVG included), upright by EXIF, fitted inside the edge without enlarging, sRGB through its ICC
// profile, flattened on white, JPEG.
func TestFlattenedJPEGIsLegacysMemoImage(t *testing.T) {
	processor, err := imaging.New(context.Background(), zap.NewNop(), config.FileImaging{PixelBudget: 100_000_000})
	require.NoError(t, err)
	flat := func(src []byte) (image.Image, int, int) {
		t.Helper()
		out, err := processor.FlattenedJPEG(t.Context(), src, 1200, 80)
		require.NoError(t, err)
		decoded, kind, err := image.Decode(bytes.NewReader(out))
		require.NoError(t, err)
		require.Equal(t, "jpeg", kind)
		return decoded, decoded.Bounds().Dx(), decoded.Bounds().Dy()
	}
	rgb := func(img image.Image, x, y int) [3]int {
		r, g, b, _ := img.At(x, y).RGBA()
		return [3]int{int(r >> 8), int(g >> 8), int(b >> 8)}
	}
	vector := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="300" height="100"><rect width="300" height="100" fill="#0000ff"/></svg>`)
	shown, width, height := flat(vector)
	require.Equal(t, []int{300, 100}, []int{width, height}, "an SVG renders at its size")
	require.Greater(t, rgb(shown, 150, 50)[2], 200)

	glass := image.NewNRGBA(image.Rect(0, 0, 40, 40)) // transparent but one opaque red corner
	glass.Set(0, 0, color.NRGBA{255, 0, 0, 255})
	var pngBytes, gifBytes bytes.Buffer
	require.NoError(t, png.Encode(&pngBytes, glass))
	palette := image.NewPaletted(image.Rect(0, 0, 40, 40), color.Palette{color.Transparent, color.RGBA{255, 0, 0, 255}})
	require.NoError(t, gif.Encode(&gifBytes, palette, nil))
	for _, transparent := range [][]byte{pngBytes.Bytes(), gifBytes.Bytes()} {
		shown, _, _ := flat(transparent)
		require.Equal(t, [3]int{255, 255, 255}, rgb(shown, 30, 30), "transparency flattened on white, not black")
	}

	rotated, err := os.ReadFile("testdata/jpg-orientation-6.jpg")
	require.NoError(t, err)
	_, width, height = flat(rotated) // stored 4032x3024 with orientation 6
	require.Equal(t, []int{900, 1200}, []int{width, height}, "turned upright by its EXIF orientation, then fitted inside 1200")

	big := image.NewRGBA(image.Rect(0, 0, 2400, 600))
	var bigBytes bytes.Buffer
	require.NoError(t, png.Encode(&bigBytes, big))
	_, width, height = flat(bigBytes.Bytes())
	require.Equal(t, []int{1200, 300}, []int{width, height}, "fitted inside the edge")

	orange := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for i := range 16 * 16 {
		orange.Set(i%16, i/16, color.RGBA{230, 120, 20, 255})
	}
	var plain bytes.Buffer
	require.NoError(t, jpeg.Encode(&plain, orange, &jpeg.Options{Quality: 95}))
	profile, err := os.ReadFile("testdata/DisplayP3-v4.icc") // saucecontrol/Compact-ICC-Profiles, CC0
	require.NoError(t, err)
	segment := append([]byte("ICC_PROFILE\x00\x01\x01"), profile...)
	tagged := append(append([]byte{0xFF, 0xD8, 0xFF, 0xE2, byte((len(segment) + 2) >> 8), byte(len(segment) + 2)}, segment...), plain.Bytes()[2:]...) // #nosec G115 -- a 494-byte segment
	untouched, _, _ := flat(plain.Bytes())
	converted, _, _ := flat(tagged)
	_, _, small := flat(plain.Bytes())
	require.Equal(t, 16, small, "a small image is never enlarged")
	require.Greater(t, rgb(converted, 8, 8)[0]-rgb(untouched, 8, 8)[0], 8, "Display P3 orange converted into sRGB: more red")
}
