package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBootConfigurationRejectsInvalidPolicyAndAmbiguousJSON(t *testing.T) {
	spacesCoreEnvironment(t)
	valid := `{"authProviders":[],"links":[],"storage":{"maxFileSize":8589934592}}`
	t.Setenv("PUBLIC_CONFIG", valid)
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.Equal(t, int64(8589934592), cfg.Public.Boot.Storage.MaxFileSize)
	for _, raw := range []string{valid + ` {}`, `{"unknown":true}`, `{"geo":{"enabled":false,"foreign":42}}`,
		`{"geo":{}}`, `{"telemetry":{"apm":{}}}`, `{"telemetry":{"sentry":{"enabled":true}}}`,
		`{"storage":{"maxFileSize":42,"allowedMime":[]}}`, `{`} {
		t.Setenv("PUBLIC_CONFIG", raw)
		_, err = LoadCore()
		require.Error(t, err)
	}
}

func TestDatabaseTransactionTimeoutIsRequiredAndReachesEveryPooledConnection(t *testing.T) {
	spacesCoreEnvironment(t)
	t.Setenv("PUBLIC_CONFIG", `{"authProviders":[],"links":[],"storage":{"maxFileSize":8589934592}}`)
	// No code default: unset, unparsable and sub-millisecond values stop startup.
	for _, raw := range []string{"", "soon", "0s", "-5s", "500us"} {
		t.Setenv("DB_TRANSACTION_TIMEOUT", raw)
		_, err := LoadCore()
		require.ErrorContains(t, err, "DB_TRANSACTION_TIMEOUT", raw)
	}
	t.Setenv("DB_TRANSACTION_TIMEOUT", "45s")
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.Equal(t, 45*time.Second, cfg.DB.TransactionTimeout)
	pool, err := cfg.DB.PoolConfig()
	require.NoError(t, err)
	require.Equal(t, "45000", pool.ConnConfig.RuntimeParams["transaction_timeout"], "the same value reaches every pooled connection")
	require.Equal(t, "off", pool.ConnConfig.RuntimeParams["jit"])
	// A pool configuration built without the bound is refused rather than left unbounded.
	_, err = (DB{URL: cfg.DB.URL}).PoolConfig()
	require.ErrorContains(t, err, "transaction timeout is required")
}

func TestOIDCHTTPTimeoutIsRequiredWhenIdentityIsEnabled(t *testing.T) {
	spacesCoreEnvironment(t)
	t.Setenv("PUBLIC_CONFIG", `{"authProviders":[],"links":[],"storage":{"maxFileSize":8589934592}}`)
	for _, raw := range []string{"", "soon", "0s", "-5s"} {
		t.Setenv("OIDC_HTTP_TIMEOUT", raw)
		_, err := LoadCore()
		require.ErrorContains(t, err, "OIDC_HTTP_TIMEOUT", raw)
	}
	t.Setenv("OIDC_HTTP_TIMEOUT", "7s")
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.Equal(t, 7*time.Second, cfg.Identity.OIDC.HTTPTimeout)
}

// The build-stamped version is the server version unless the deployment configures one.
func TestServerVersionStampedWithConfigOverride(t *testing.T) {
	spacesCoreEnvironment(t)
	t.Cleanup(func() { Version = "" })
	Version = "v1.2.3"
	t.Setenv("PUBLIC_CONFIG", `{"authProviders":[]}`)
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.JSONEq(t, `{"server":"1.2.3"}`, string(cfg.Public.Boot.Versions))
	t.Setenv("PUBLIC_CONFIG", `{"authProviders":[],"versions":{"server":"9.0.0"}}`)
	cfg, err = LoadCore()
	require.NoError(t, err)
	require.JSONEq(t, `{"server":"9.0.0"}`, string(cfg.Public.Boot.Versions))
	Version = ""
	t.Setenv("PUBLIC_CONFIG", `{"authProviders":[]}`)
	cfg, err = LoadCore()
	require.NoError(t, err)
	require.Nil(t, cfg.Public.Boot.Versions)
}
