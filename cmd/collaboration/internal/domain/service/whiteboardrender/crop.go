package whiteboardrender

import "math"

// cropViewport reverses the editor's natural-pixel export scaling and centered padding.
func cropViewport(c *Crop, left, top float64, w, h int) (Crop, bool) {
	const ratio = float64(sceneWidth) / sceneHeight
	if c == nil || c.X < 0 || c.Y < 0 || c.Width < 1 || c.Height < 1 || math.Abs(c.Width/c.Height-ratio) > .01 {
		return Crop{}, false
	}
	scale := previewExportScale(w, h)
	width, height := math.Trunc(math.Min(float64(w)*scale, 12000)), math.Trunc(math.Min(float64(h)*scale, 12000))
	paddedWidth, paddedHeight := width, height
	if math.Abs(width/height-ratio) >= .01 {
		if width/height > ratio {
			paddedHeight = math.Round(width / ratio)
		} else {
			paddedWidth = math.Round(height * ratio)
		}
	}
	if c.X+c.Width > paddedWidth || c.Y+c.Height > paddedHeight {
		return Crop{}, false
	}
	return Crop{
		X:     left + (c.X-(paddedWidth-width)/2)/scale,
		Y:     top + (c.Y-(paddedHeight-height)/2)/scale,
		Width: c.Width / scale, Height: c.Height / scale,
	}, true
}

func previewExportScale(w, h int) float64 {
	if w <= 500 || h <= 200 {
		return math.Ceil(max(500/float64(w), 200/float64(h)))
	}
	longest := float64(max(w, h))
	for _, scale := range []float64{1, .75, .5, .25, .1} {
		if longest*scale <= 12000 {
			return scale
		}
	}
	return .05
}
