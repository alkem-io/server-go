package config

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFileImagingResourceConfiguration(t *testing.T) {
	setFileServeEnv(t)
	for _, key := range []string{"IMAGE_PIXEL_BUDGET", "VIPS_STREAM_DISC_THRESHOLD", "VIPS_PIPE_READ_LIMIT", "VIPS_SCRATCH_DIR"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	cfg, err := LoadFile()
	require.NoError(t, err)
	require.Equal(t, int64(100_000_000), cfg.Imaging.PixelBudget)
	for _, key := range []string{"IMAGE_PIXEL_BUDGET", "VIPS_STREAM_DISC_THRESHOLD", "VIPS_PIPE_READ_LIMIT"} {
		t.Run(key, func(t *testing.T) {
			for _, invalid := range []string{"invalid", "-1", "9223372036854775808"} {
				t.Setenv(key, invalid)
				_, err := LoadFile()
				require.ErrorContains(t, err, key)
			}
			t.Setenv(key, "64")
			_, err := LoadFile()
			require.NoError(t, err)
		})
	}
	t.Setenv("IMAGE_PIXEL_BUDGET", "0")
	_, err = LoadFile()
	require.ErrorContains(t, err, "IMAGE_PIXEL_BUDGET")
}
