package config

import (
	"fmt"
	"strconv"
)

type FileImaging struct {
	PixelBudget   int64
	DiscThreshold int64
	PipeReadLimit int64
	ScratchDir    string
}

func loadFileImaging(inputs *Inputs) (FileImaging, error) {
	cfg := FileImaging{ScratchDir: inputs.String("VIPS_SCRATCH_DIR", "")}
	for _, setting := range []struct {
		name, fallback string
		target         *int64
		minimum        int64
	}{
		{"IMAGE_PIXEL_BUDGET", "100000000", &cfg.PixelBudget, 1},
		{"VIPS_STREAM_DISC_THRESHOLD", "0", &cfg.DiscThreshold, 0},
		{"VIPS_PIPE_READ_LIMIT", "0", &cfg.PipeReadLimit, 0},
	} {
		value, err := strconv.ParseInt(inputs.String(setting.name, setting.fallback), 10, 64)
		if err != nil || value < setting.minimum {
			return FileImaging{}, fmt.Errorf("%s must be an integer >= %d", setting.name, setting.minimum)
		}
		*setting.target = value
	}
	return cfg, nil
}
