package config

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func spacesCoreEnvironment(t *testing.T) {
	t.Helper()
	for name, value := range map[string]string{
		"DB_TRANSACTION_TIMEOUT": "30s", "IDENTITY_ENABLED": "true", "CAPABILITY_CONSUMER_BACKOFF": "1s,5s",
		"ENVIRONMENT": "test", "KRATOS_OIDC_ENABLED_PROVIDERS": "", "ENABLE_NON_INTERACTIVE_LOGIN": "false",
		"SESSION_SIGNING_KEY": strings.Repeat("ab", 32), "PRE_AUTH_COOKIE_SIGNING_KEY": strings.Repeat("cd", 32),
		"OIDC_HTTP_TIMEOUT":              "5s",
		"OIDC_SESSION_COOKIE_IDLE_TTL_S": "1209600", "OIDC_SESSION_COOKIE_ABSOLUTE_TTL_S": "2592000",
		"TRUSTED_PROXY_CIDRS": "", "TRUSTED_PROXY_MAX_HOPS": "",
		"PUBLIC_CONFIG": `{"links":[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"}]}`,
	} {
		t.Setenv(name, value)
	}
}

func TestSpacesCoreConfigHasNoUnservedRuntimeDependencies(t *testing.T) {
	spacesCoreEnvironment(t)
	for _, key := range []string{"MATRIX_SERVER_NAME", "MATRIX_HOMESERVER_URL", "MATRIX_MAX_REQUEST_BYTES",
		"MATRIX_SYNC_TOKEN_KEY", "MATRIX_SYNC_MAX_WAIT", "MATRIX_SYNC_POLL", "MATRIX_SYNC_TYPING_HORIZON",
		"UPLOAD_PRIVATE_KEY", "WOPI_PUBLIC_KEYS", "CORE_INTERNAL_ADDRESS"} {
		t.Setenv(key, "")
	}
	t.Setenv("PUBLIC_CONFIG", `{"links":[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"}],"telemetry":{},"storage":{"maxFileSize":0}}`)
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.Equal(t, Matrix{}, cfg.Matrix)
	require.Equal(t, []time.Duration{time.Second, 5 * time.Second}, cfg.CapabilityConsumerBackoff)
	require.JSONEq(t, `[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"}]`, string(cfg.Public.Boot.Links))
	require.Equal(t, 30*time.Second, cfg.DB.TransactionTimeout)
	require.Equal(t, 5*time.Second, cfg.Identity.OIDC.HTTPTimeout)
}

func TestCoreLoadsExplicitMatrixSyncConfiguration(t *testing.T) {
	spacesCoreEnvironment(t)
	for key, value := range map[string]string{
		"MATRIX_SERVER_NAME": "platform.test", "MATRIX_HOMESERVER_URL": "https://platform.test",
		"MATRIX_MAX_REQUEST_BYTES": "1048576", "MATRIX_SYNC_TOKEN_KEY": strings.Repeat("ef", 32),
		"MATRIX_SYNC_MAX_WAIT": "20s", "MATRIX_SYNC_POLL": "1s", "MATRIX_SYNC_TYPING_HORIZON": "10m",
	} {
		t.Setenv(key, value)
	}
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.Equal(t, "platform.test", cfg.Matrix.ServerName)
	require.Equal(t, 20*time.Second, cfg.Matrix.Sync.MaxWait)

	t.Setenv("MATRIX_SYNC_TOKEN_KEY", "")
	_, err = LoadCore()
	require.ErrorContains(t, err, "MATRIX_SYNC_TOKEN_KEY")

	t.Setenv("MATRIX_SYNC_TOKEN_KEY", "abcd")
	_, err = LoadCore()
	require.ErrorContains(t, err, "MATRIX_SYNC_TOKEN_KEY")

	t.Setenv("MATRIX_SYNC_TOKEN_KEY", strings.Repeat("ef", 32))
	t.Setenv("MATRIX_HOMESERVER_URL", "platform.test")
	_, err = LoadCore()
	require.ErrorContains(t, err, "MATRIX_HOMESERVER_URL")
}

func TestSpacesCoreConfigRetainsBFFSecurityRefusals(t *testing.T) {
	for _, test := range []struct{ key, value, message string }{
		{"IDENTITY_ENABLED", "false", "IDENTITY_ENABLED"},
		{"ENABLE_NON_INTERACTIVE_LOGIN", "true", "non-interactive login"},
		{"SESSION_SIGNING_KEY", "", "SESSION_SIGNING_KEY"},
		{"PRE_AUTH_COOKIE_SIGNING_KEY", "", "PRE_AUTH_COOKIE_SIGNING_KEY"},
		{"OIDC_HTTP_TIMEOUT", "0s", "OIDC_HTTP_TIMEOUT"},
		{"OIDC_SESSION_COOKIE_IDLE_TTL_S", "", "OIDC_SESSION_COOKIE_IDLE_TTL_S"},
		{"OIDC_SESSION_COOKIE_IDLE_TTL_S", "soon", "OIDC_SESSION_COOKIE_IDLE_TTL_S"},
		{"OIDC_SESSION_COOKIE_ABSOLUTE_TTL_S", "-1", "OIDC_SESSION_COOKIE_ABSOLUTE_TTL_S"},
		{"OIDC_SESSION_COOKIE_ABSOLUTE_TTL_S", "9223372037", "OIDC_SESSION_COOKIE_ABSOLUTE_TTL_S"},
		{"DB_TRANSACTION_TIMEOUT", "0s", "DB_TRANSACTION_TIMEOUT"},
		{"DATABASE_POOL_MAX_LIFETIME", "-1h", "DATABASE_POOL_MAX_LIFETIME"},
		{"DATABASE_POOL_MAX_IDLE", "soon", "DATABASE_POOL_MAX_IDLE"},
		{"CAPABILITY_CONSUMER_BACKOFF", "", "CAPABILITY_CONSUMER_BACKOFF"},
		{"CAPABILITY_CONSUMER_BACKOFF", "1s,0s", "CAPABILITY_CONSUMER_BACKOFF"},
		{"CAPABILITY_CONSUMER_BACKOFF", "1s,soon", "CAPABILITY_CONSUMER_BACKOFF"},
	} {
		t.Run(test.key, func(t *testing.T) {
			spacesCoreEnvironment(t)
			t.Setenv(test.key, test.value)
			cfg, err := LoadCore()
			require.ErrorContains(t, err, test.message)
			require.Nil(t, cfg)
		})
	}
	t.Run("production cookie", func(t *testing.T) {
		spacesCoreEnvironment(t)
		t.Setenv("ENVIRONMENT", "production")
		t.Setenv("OIDC_SESSION_COOKIE_SECURE", "false")
		cfg, err := LoadCore()
		require.ErrorContains(t, err, "OIDC_SESSION_COOKIE_SECURE")
		require.Nil(t, cfg)
	})
}
