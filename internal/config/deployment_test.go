package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestCoreConfigurationPrecedence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alkemio.yml")
	require.NoError(t, os.WriteFile(path, []byte(`
shared:
  platform_timezone: UTC
  file_cache:
    reconcile_interval: 2m
core:
  db_transaction_timeout: 20s
  database_pool_max: 12
  database_pool_min: 4
  database_pool_max_lifetime: 12h
  database_pool_max_idle: 30m
  identity_enabled: true
  kratos_oidc_enabled_providers: [github, partner-SAML]
  oidc_http_timeout: 5s
  oidc_session_cookie_idle_ttl_s: 60
  oidc_session_cookie_absolute_ttl_s: 120
  capability_consumer_backoff: [1s, 2s]
  file_internal_url: http://file:8443/
  identity_capture_poll_interval: 4s
  port: 8089
  dev_mode: true
  email_from: mail@example.test
  apns_bundle_id: example.app
  public:
    auth_providers: [oidc]
    links: [{key: domain, url: "${PUBLIC_BASE_URL}"}]
    geo: {enabled: false, endpoint: "${PUBLIC_BASE_URL}/api/public/rest/geo"}
    default_language: nl
    features: {whiteboards: false}
  notifications:
    inbox: {days: 30, cap: 50}
  bootstrap:
    storage_targets:
      - {name: local, kind: filesystem, endpoint: /tmp, bucket: null}
file:
  cache: {max_residence: 12h}
`), 0o600))
	t.Setenv("ALKEMIO_CONFIG_PATH", path)
	t.Setenv("KRATOS_CAPTURE_DATABASE_URL", "postgres://capture.test/kratos")
	t.Setenv("SESSION_SIGNING_KEY", strings.Repeat("ab", 32))
	t.Setenv("PRE_AUTH_COOKIE_SIGNING_KEY", strings.Repeat("cd", 32))
	t.Setenv("PORT", "8090")
	t.Setenv("PUBLIC_BASE_URL", "http://localhost:3100/")
	t.Setenv("DEV_MODE", "false")
	t.Setenv("DATABASE_POOL_MAX_LIFETIME", "24h")
	t.Setenv("FILE_CACHE_RECONCILE_INTERVAL", "3m")
	t.Setenv("PUBLIC_CONFIG", `{"authProviders":[]}`)
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.Equal(t, 8090, cfg.Server.Port)
	require.False(t, cfg.Server.DevMode)
	require.Equal(t, 20*time.Second, cfg.DB.TransactionTimeout)
	pool, err := cfg.DB.PoolConfig()
	require.NoError(t, err)
	require.EqualValues(t, 12, pool.MaxConns)
	require.EqualValues(t, 4, pool.MinConns)
	require.Equal(t, 24*time.Hour, pool.MaxConnLifetime)
	require.Equal(t, time.Hour, pool.MaxConnLifetimeJitter)
	require.Equal(t, 30*time.Minute, pool.MaxConnIdleTime)
	require.Equal(t, "http://file:8443", cfg.DocumentOpen.FileInternalURL)
	require.Equal(t, 4*time.Second, cfg.IdentityCapture.PollInterval)
	require.Equal(t, 3*time.Minute, cfg.Policy.Shared.FileCache.ReconcileInterval)
	require.Equal(t, "UTC", cfg.Policy.Shared.PlatformTimezone)
	require.Equal(t, []string{"github", "partner-SAML"}, cfg.Policy.Identity.OIDCProviders)
	require.Equal(t, "nl", cfg.Policy.Public.DefaultLanguage)
	require.False(t, cfg.Policy.Public.Features["whiteboards"])
	require.True(t, cfg.Policy.Public.Features["notifications"])
	require.True(t, cfg.Policy.Public.Features["subscriptions"])
	require.Equal(t, Inbox{Days: 30, Cap: 50}, cfg.Policy.Inbox)
	require.Equal(t, 168*time.Hour, cfg.Policy.Shared.DocumentDraftTTL)
	require.Equal(t, []string{}, cfg.Public.Boot.AuthProviders)
	require.JSONEq(t, `[{"key":"domain","url":"http://localhost:3100"}]`, string(cfg.Public.Boot.Links))
	require.JSONEq(t, `{"enabled":false,"endpoint":"http://localhost:3100/api/public/rest/geo"}`, string(cfg.Public.Boot.Geo))
	require.Len(t, cfg.Bootstrap.StorageTargets, 1)
	t.Setenv("PORT", "broken")
	_, err = LoadCore()
	require.ErrorContains(t, err, "PORT must be an integer")
}

func TestCoreOIDCProviderListRequired(t *testing.T) {
	spacesCoreEnvironment(t)
	const key = "KRATOS_OIDC_ENABLED_PROVIDERS"
	path := filepath.Join(t.TempDir(), "alkemio.yml")
	t.Setenv("ALKEMIO_CONFIG_PATH", path)
	require.NoError(t, os.WriteFile(path, []byte("core: {kratos_oidc_enabled_providers: [github]}"), 0o600))
	t.Setenv(key, " partner-SAML , apple ")
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.Equal(t, []string{"partner-SAML", "apple"}, cfg.Policy.Identity.OIDCProviders)

	t.Setenv(key, "")
	cfg, err = LoadCore()
	require.NoError(t, err)
	require.Empty(t, cfg.Policy.Identity.OIDCProviders)

	require.NoError(t, os.Unsetenv(key))
	require.NoError(t, os.WriteFile(path, []byte("core: {kratos_oidc_enabled_providers: []}"), 0o600))
	cfg, err = LoadCore()
	require.NoError(t, err)
	require.Empty(t, cfg.Policy.Identity.OIDCProviders)

	t.Setenv("ALKEMIO_CONFIG_PATH", "")
	cfg, err = LoadCore()
	require.ErrorContains(t, err, key)
	require.Nil(t, cfg)
}

func TestCoreSweepIntervalMustFitTicker(t *testing.T) {
	spacesCoreEnvironment(t)
	t.Setenv("ALKEMIO_CONFIG_PATH", "")
	t.Setenv("SWEEPER_INTERVAL_S", "")
	require.NoError(t, os.Unsetenv("SWEEPER_INTERVAL_S"))
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.Equal(t, 60, cfg.Sweep.IntervalS)

	for _, value := range []string{"0", "-1", "not a number", "9223372037"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("SWEEPER_INTERVAL_S", value)
			cfg, err := LoadCore()
			require.ErrorContains(t, err, "SWEEPER_INTERVAL_S")
			require.Nil(t, cfg)
		})
	}

	path := filepath.Join(t.TempDir(), "alkemio.yml")
	require.NoError(t, os.WriteFile(path, []byte("core: {sweeper_interval_s: 0}\n"), 0o600))
	t.Setenv("ALKEMIO_CONFIG_PATH", path)
	cfg, err = LoadCore()
	require.ErrorContains(t, err, "SWEEPER_INTERVAL_S")
	require.Nil(t, cfg)

	t.Setenv("SWEEPER_INTERVAL_S", "25")
	cfg, err = LoadCore()
	require.NoError(t, err)
	require.Equal(t, 25, cfg.Sweep.IntervalS)
}

func TestDeploymentYAMLRefusesInvalidDocuments(t *testing.T) {
	for _, test := range []struct{ yaml, errorPart string }{
		{"null\n", "mapping"},
		{"other: {}\n", "field other"},
		{"shared: {platform_timezone: null}\n", "shared.platform_timezone"},
		{"shared: {document_draft_ttl: 0s}\n", "shared.document_draft_ttl"},
		{"core: {}\n---\nfile: {}\n", "one YAML document"},
		{"core: {port: 1, port: 2}\n", "already defined"},
		{"core: {port: null}\n", "core.port"},
	} {
		t.Run(test.yaml, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "alkemio.yml")
			require.NoError(t, os.WriteFile(path, []byte(test.yaml), 0o600))
			t.Setenv("ALKEMIO_CONFIG_PATH", path)
			_, err := OpenInputs("core")
			require.ErrorContains(t, err, test.errorPart)
		})
	}
}

// A key the service does not read, such as a setting an upgrade removed, never stops the start: it is recorded for the
// service to log once, and every setting the service does read still loads.
func TestDeploymentYAMLIgnoresUnknownSettingsWithAWarning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alkemio.yml")
	require.NoError(t, os.WriteFile(path, []byte("core: {port: 3000, bootstrap_admins: [], matrix_sync_poll: 1s}\n"), 0o600))
	t.Setenv("ALKEMIO_CONFIG_PATH", path)
	inputs, err := OpenInputs("core")
	require.NoError(t, err)
	unknown := inputs.UnknownSettings()
	require.NotNil(t, unknown)
	require.Equal(t, path, unknown.File)
	require.Equal(t, "core", unknown.Service)
	require.Equal(t, []string{"bootstrap_admins", "matrix_sync_poll"}, unknown.Keys)
	core, logs := observer.New(zap.WarnLevel)
	unknown.Log(zap.New(core))
	require.Equal(t, 1, logs.Len())
	require.Equal(t, "unknown deployment settings are ignored", logs.All()[0].Message)
	(*UnknownSettings)(nil).Log(zap.NewNop())
	// a typo in a key the service requires is still caught: the required key is missing
	_, err = LoadCore()
	require.Error(t, err)
}

func TestFileLoadsSharedAndOwnedSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alkemio.yml")
	fixture := `
shared:
  document_draft_ttl: 6h
  file_cache:
    reconcile_interval: 2m
core:
  db_transaction_timeout: 10s
file:
  db_transaction_timeout: 20s
  cache:
    max_residence: 36h
  core_internal_url: http://core:8443
  file_cache_dir: /cache
  file_cache_bytes: 1024
  file_replica_interval: 30s
`
	require.NoError(t, os.WriteFile(path, []byte(fixture), 0o600))
	t.Setenv("ALKEMIO_CONFIG_PATH", path)
	t.Setenv("DATABASE_URL", "postgres://file.test/alkemio")
	t.Setenv("UPLOAD_PUBLIC_KEYS", `{"test":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`)
	t.Setenv("FILE_CACHE_RECONCILE_INTERVAL", "4m")

	file, err := LoadFile()
	require.NoError(t, err)
	require.Equal(t, 20*time.Second, file.DB.TransactionTimeout)
	require.Equal(t, 6*time.Hour, file.Shared.DocumentDraftTTL)
	require.Equal(t, 4*time.Minute, file.Shared.FileCache.ReconcileInterval)
	require.Equal(t, 36*time.Hour, file.CacheMaxResidence)

	invalid := strings.Replace(fixture, "max_residence: 36h", "max_residence: 0s", 1)
	require.NoError(t, os.WriteFile(path, []byte(invalid), 0o600))
	_, err = LoadFile()
	require.ErrorContains(t, err, "max_residence")
}
