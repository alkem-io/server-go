package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIdentityCaptureRequiresDatabaseAndValidDurations(t *testing.T) {
	spacesCoreEnvironment(t)
	t.Setenv("KRATOS_DATABASE_URL", "postgres://owner:private@localhost/provider")
	t.Setenv("KRATOS_CAPTURE_DATABASE_URL", "")
	t.Setenv("IDENTITY_CAPTURE_POLL_INTERVAL", "1s")
	_, err := LoadCore()
	require.ErrorContains(t, err, "KRATOS_CAPTURE_DATABASE_URL")
	t.Setenv("KRATOS_CAPTURE_DATABASE_URL", "postgres://owner@localhost/provider")
	key := "IDENTITY_CAPTURE_POLL_INTERVAL"
	for _, raw := range []string{"0s", "-1s", "soon", "9223372036854775808ns"} {
		t.Run(key+raw, func(t *testing.T) {
			t.Setenv(key, raw)
			_, err := LoadCore()
			require.ErrorContains(t, err, key)
		})
	}
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.Equal(t, time.Second, cfg.IdentityCapture.PollInterval)
	require.Equal(t, "postgres://owner@localhost/provider", cfg.IdentityCapture.DatabaseURL)
}
