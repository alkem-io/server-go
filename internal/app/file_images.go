package app

import (
	"context"
	"errors"
	"io"
)

var ErrImagePixelBudget = errors.New("image pixel budget exceeded")

var ErrImagingUnavailable = errors.New("file imaging requires the vips build")

type ImageResult struct {
	MIME   string
	Width  int
	Height int
}

type ImageProcessor interface {
	MeasureDims(context.Context, io.Reader, string) (int, int, error)
	Process(context.Context, io.Reader, io.Writer, string) (ImageResult, error)
}

type ImageThumbnailer interface {
	Thumbnail(ctx context.Context, src io.Reader, dst io.Writer, width, height int, crop bool) error
}
