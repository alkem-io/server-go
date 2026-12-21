package main

import (
	"log"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func captureCoreStartupOutput(t *testing.T) *os.File {
	t.Helper()
	output, err := os.CreateTemp(t.TempDir(), "core-stdout")
	require.NoError(t, err)
	original, standard := os.Stdout, log.Writer()
	os.Stdout = output
	t.Cleanup(func() {
		os.Stdout = original
		log.SetOutput(standard)
		require.NoError(t, output.Close())
	})
	return output
}

func assertCoreLoggingStartupRefusal(t *testing.T, output *os.File) {
	t.Helper()
	const privateValue = "private-person@example.test"
	t.Setenv("LOG_LEVEL", privateValue)
	require.Equal(t, 1, realMain(t.Context()))
	data, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	require.Contains(t, string(data), `"setting":"LOG_LEVEL"`)
	require.Contains(t, string(data), `LOG_LEVEL is invalid`)
	require.NotContains(t, string(data), privateValue)
}

func TestCoreStartupRefusesMissingBFFBeforeDependencies(t *testing.T) {
	// Serial: sets the environment for the test.
	t.Setenv("DB_TRANSACTION_TIMEOUT", "30s")
	t.Setenv("DATABASE_URL", "invalid database URL")
	t.Setenv("MATRIX_MAX_REQUEST_BYTES", "1048576")
	t.Setenv("MATRIX_SERVER_NAME", "example.test")
	t.Setenv("MATRIX_HOMESERVER_URL", "https://matrix.example.test")
	t.Setenv("IDENTITY_ENABLED", "false")
	t.Setenv("ENABLE_NON_INTERACTIVE_LOGIN", "false")
	t.Setenv("ENVIRONMENT", "test")
	t.Setenv("PUBLIC_CONFIG", "")
	t.Setenv("BOOTSTRAP_ADMINS", "")
	t.Setenv("CAPABILITY_CONSUMER_BACKOFF", "")
	output := captureCoreStartupOutput(t)
	require.Equal(t, 1, realMain(t.Context()))
	data, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	require.Contains(t, string(data), `"errorMessage":"Core configuration: IDENTITY_ENABLED must be true for core BFF login"`)
}

func TestCoreStartupReportsDatabaseExitWithoutConnectionValues(t *testing.T) {
	// Serial: sets the environment for the test.
	for key, value := range map[string]string{
		"ALKEMIO_CONFIG_PATH": "", "DB_TRANSACTION_TIMEOUT": "30s",
		"DATABASE_URL":     "postgres://core:private-password@localhost:invalid/db",
		"IDENTITY_ENABLED": "true", "ENABLE_NON_INTERACTIVE_LOGIN": "false", "ENVIRONMENT": "test",
		"SESSION_SIGNING_KEY": strings.Repeat("ab", 32), "PRE_AUTH_COOKIE_SIGNING_KEY": strings.Repeat("cd", 32),
		"OIDC_HTTP_TIMEOUT": "5s", "OIDC_SESSION_COOKIE_IDLE_TTL_S": "3600", "OIDC_SESSION_COOKIE_ABSOLUTE_TTL_S": "10800",
		"CAPABILITY_CONSUMER_BACKOFF": "5s", "PUBLIC_CONFIG": "", "KRATOS_OIDC_ENABLED_PROVIDERS": "",
		"LOG_LEVEL": "info", "LOG_FORMAT": "json",
	} {
		t.Setenv(key, value)
	}
	output := captureCoreStartupOutput(t)
	require.Equal(t, 1, realMain(t.Context()))
	data, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	require.Contains(t, string(data), `"message":"server exited with error"`)
	require.Contains(t, string(data), `"errorMessage":"Core runtime: db config: invalid database connection settings"`)
	require.NotContains(t, string(data), "private-password")
	require.NotContains(t, string(data), "localhost")
	t.Run("invalid logging value", func(t *testing.T) { assertCoreLoggingStartupRefusal(t, output) })
}
