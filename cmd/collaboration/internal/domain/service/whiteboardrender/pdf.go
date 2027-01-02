package whiteboardrender

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image/png"
	"math"

	yjs "github.com/antst/go-yjs/crdt"
	"github.com/mgilbir/aster"
)

// A whiteboard PDF is one page shaped like the board, with the area of an A4 page, drawn at 150 DPI as a memo PDF's images are:
// about 2.2 megapixels whatever the board's shape (#245). Its sides stay within the largest page PDF readers open; a board longer
// than that is centred on the longest such page.
const (
	pdfDPI      = 150.0
	pdfPageArea = 595.28 * 841.89 // pt², an A4 page
	pdfMaxSide  = 14400.0         // pt
)

// pdfSize is the PDF page's pixel size for a board view of width × height scene units.
func pdfSize(width, height float64) (int, int) {
	limit := pdfMaxSide * pdfMaxSide / pdfPageArea
	aspect := min(max(width/height, 1/limit), limit)
	pixels := pdfPageArea * (pdfDPI / 72) * (pdfDPI / 72)
	return max(1, int(math.Round(math.Sqrt(pixels*aspect)))), max(1, int(math.Round(math.Sqrt(pixels/aspect))))
}

// RenderPDF renders the complete saved scene on its own one-page PDF, refusing an incomplete rendition as Render does. Aster's
// PDF path draws a data: PNG, while the scene SVG itself cannot go to PDF (a labeled arrow paints a <mask> its PDF path
// rejects), so the page holds the scene's PNG at pdfDPI.
func RenderPDF(ctx context.Context, doc *yjs.Doc, load AssetLoader) ([]byte, error) {
	raster, err := render(ctx, doc, nil, load, pdfSize, nil)
	if err != nil {
		return nil, err
	}
	size, err := png.DecodeConfig(bytes.NewReader(raster))
	if err != nil {
		return nil, err
	}
	engine, err := aster.New(aster.WithMemoryLimit(renderMemory), aster.WithPixelWorkLimit(math.MaxInt), aster.WithTimeout(0))
	if err != nil {
		return nil, err
	}
	defer func() { _ = engine.Close() }()
	width, height := float64(size.Width)*72/pdfDPI, float64(size.Height)*72/pdfDPI
	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%g" height="%g"><image width="%[1]g" height="%[2]g" href="data:image/png;base64,%s"/></svg>`,
		width, height, base64.StdEncoding.EncodeToString(raster))
	return engine.SVGToPDF(svg, aster.WithContext(ctx))
}
