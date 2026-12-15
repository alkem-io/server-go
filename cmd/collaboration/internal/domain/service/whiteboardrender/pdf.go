package whiteboardrender

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"

	"github.com/mgilbir/aster"
)

// PDF places the scene's PNG as the only element of an SVG page and turns it into a one-page PDF: aster's
// PDF path draws a data: PNG, while the scene SVG itself cannot go to PDF (a labeled arrow paints a <mask> its PDF path rejects).
func PDF(ctx context.Context, png []byte) ([]byte, error) {
	engine, err := aster.New(aster.WithMemoryLimit(renderMemory), aster.WithPixelWorkLimit(math.MaxInt), aster.WithTimeout(0))
	if err != nil {
		return nil, err
	}
	defer func() { _ = engine.Close() }()
	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d"><image width="%[1]d" height="%[2]d" href="data:image/png;base64,%s"/></svg>`,
		sceneWidth, sceneHeight, base64.StdEncoding.EncodeToString(png))
	return engine.SVGToPDF(svg, aster.WithContext(ctx))
}
