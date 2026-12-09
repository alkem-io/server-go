package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFileLoadDoesNotRequireCoreConsumerBackoff(t *testing.T) {
	setFileServeEnv(t)
	for _, raw := range []string{"", "not a consumer setting"} {
		t.Setenv("CAPABILITY_CONSUMER_BACKOFF", raw)
		_, err := LoadFile()
		require.NoError(t, err, "file configuration must not require a core-only retry policy")
	}
}

func TestCoreLoadRefusesInvalidSharedConfiguration(t *testing.T) {
	spacesCoreEnvironment(t)
	t.Setenv("DB_TRANSACTION_TIMEOUT", "0s")
	cfg, err := LoadCore()
	require.ErrorContains(t, err, "DB_TRANSACTION_TIMEOUT")
	require.Nil(t, cfg)
}
