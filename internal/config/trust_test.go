package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTrustSettingsComeFromEnvOverYAMLAndMarkASigner(t *testing.T) {
	t.Setenv("ALKEMIO_CONFIG_PATH", "")
	inputs, err := OpenInputs("file")
	require.NoError(t, err)
	none := loadTrust(inputs)
	require.False(t, none.Present, "no TRUST_GATEWAY_* setting: no signer")
	require.Empty(t, none.Lookup("TRUST_GATEWAY_MODE"))

	path := filepath.Join(t.TempDir(), "alkemio.yml")
	require.NoError(t, os.WriteFile(path, []byte("file:\n  trust_gateway_mode: live\n  trust_gateway_env: production\n"), 0o600))
	t.Setenv("ALKEMIO_CONFIG_PATH", path)
	t.Setenv("TRUST_GATEWAY_ENV", "acceptance")
	inputs, err = OpenInputs("file")
	require.NoError(t, err)
	trust := loadTrust(inputs)
	require.True(t, trust.Present)
	require.Equal(t, "live", trust.Lookup("TRUST_GATEWAY_MODE"), "a value set only in alkemio.yml reaches the gateway")
	require.Equal(t, "acceptance", trust.Lookup("TRUST_GATEWAY_ENV"), "env over alkemio.yml")
	require.Empty(t, trust.Lookup("TRUST_GATEWAY_TSA_URL"))

	require.NoError(t, os.WriteFile(path, []byte("file:\n  trust_gateway_mode: {not: scalar}\n"), 0o600))
	t.Setenv("TRUST_GATEWAY_ENV", "")
	inputs, err = OpenInputs("file")
	require.NoError(t, err)
	trust = loadTrust(inputs)
	require.True(t, trust.Present)
	require.NoError(t, trust.Err(), "presence parses nothing: only the build with the signer validates the values")
	trust.Lookup("TRUST_GATEWAY_MODE")
	require.ErrorContains(t, trust.Err(), "TRUST_GATEWAY_MODE", "the signer's read reports the input it could not read")
}
