package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func TestLoggingSettingsAreScopedToEachService(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alkemio.yml")
	require.NoError(t, os.WriteFile(path, []byte(`core:
  logging: {level: error, format: console, access_log: true, request_timing: true}
file:
  logging: {level: debug}
collaboration:
  logging: {}
`), 0o600))
	t.Setenv("ALKEMIO_CONFIG_PATH", path)
	for _, tc := range []struct {
		service, format string
		level           zapcore.Level
		access          bool
	}{
		{"core", "console", zap.ErrorLevel, true},
		{"file", "json", zap.DebugLevel, false},
		{"collaboration", "json", zap.InfoLevel, false},
	} {
		inputs, err := OpenInputs(tc.service)
		require.NoError(t, err)
		settings := inputs.Logging()
		require.NoError(t, inputs.Err())
		require.Equal(t, tc.level, settings.Level)
		require.Equal(t, tc.format, settings.Format)
		require.Equal(t, tc.access, settings.AccessLog)
		require.Equal(t, tc.service == "core", settings.RequestTiming)
	}

	t.Setenv("LOG_LEVEL", "warn")
	t.Setenv("LOG_FORMAT", "json")
	core, err := OpenInputs("core")
	require.NoError(t, err)
	settings := core.Logging()
	require.NoError(t, core.Err())
	require.Equal(t, zap.WarnLevel, settings.Level)
	require.Equal(t, "json", settings.Format)
	require.True(t, settings.AccessLog)

	t.Setenv("LOG_FORMAT", "xml")
	core.Logging()
	require.ErrorContains(t, core.Err(), "LOG_FORMAT")
	t.Setenv("LOG_LEVEL", "")
	file, err := OpenInputs("file")
	require.NoError(t, err)
	file.Logging()
	require.ErrorContains(t, file.Err(), "LOG_LEVEL")
}
