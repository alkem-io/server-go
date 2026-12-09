//go:build !vips

package imaging

import (
	"context"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

func New(context.Context, *zap.Logger, config.FileImaging) (app.ImageProcessor, error) {
	return nil, app.ErrImagingUnavailable
}
