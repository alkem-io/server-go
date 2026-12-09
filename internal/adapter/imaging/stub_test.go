//go:build !vips

package imaging_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/imaging"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

func TestStubNeverPassesBytesThrough(t *testing.T) {
	processor, err := imaging.New(context.Background(), zap.NewNop(), config.FileImaging{PixelBudget: 100_000_000})
	require.ErrorIs(t, err, app.ErrImagingUnavailable)
	require.Nil(t, processor)
}
