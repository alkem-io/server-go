package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNonInteractiveLoginConfigSafety(t *testing.T) {
	valid := NonInteractive{Enabled: true, SigningKey: strings.Repeat("ab", 32), TokenTTLS: 14400}
	require.NoError(t, valid.validate(false))
	require.ErrorContains(t, valid.validate(true), "forbidden in production")
	valid.Enabled = false
	require.ErrorContains(t, valid.validate(true), "forbidden in production")
	require.NoError(t, NonInteractive{}.validate(true))
	invalid := NonInteractive{Enabled: true, SigningKey: strings.Repeat("!", 64), TokenTTLS: 14400}
	require.ErrorContains(t, invalid.validate(false), "must decode")
}
