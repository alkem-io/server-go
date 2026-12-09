package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func setFileServeEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "postgres://localhost:5432/db")
	t.Setenv("DB_TRANSACTION_TIMEOUT", "30s")
	t.Setenv("CORE_INTERNAL_URL", "http://core:8443")
	t.Setenv("FILE_CACHE_DIR", "/var/cache/file")
	t.Setenv("FILE_CACHE_BYTES", "1073741824")
	t.Setenv("FILE_CORE_TIMEOUT", "10s")
	t.Setenv("FILE_PORT", "4003")
	t.Setenv("UPLOAD_PUBLIC_KEYS", `{"test":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`)
	t.Setenv("FILE_REPLICA_INTERVAL", "30s")
}

func TestLoadFilePicksUpServeSettings(t *testing.T) {
	setFileServeEnv(t)
	cfg, err := LoadFile()
	require.NoError(t, err)
	require.Equal(t, FileServe{
		DB:   DB{URL: "postgres://localhost:5432/db", TransactionTimeout: 30 * time.Second},
		Port: 4003, CoreInternalURL: "http://core:8443", CoreTimeout: 10 * time.Second,
		CacheDirectory: "/var/cache/file", CacheBytes: 1073741824,
	}, cfg.FileServe)
}

func TestLoadFileServeRefusesMissingOrInvalidSettings(t *testing.T) {
	for name, tc := range map[string]struct{ key, value, want string }{
		"database url":        {"DATABASE_URL", "", "DATABASE_URL is required"},
		"transaction timeout": {"DB_TRANSACTION_TIMEOUT", "0s", "DB_TRANSACTION_TIMEOUT is required"},
		"core url":            {"CORE_INTERNAL_URL", "", "CORE_INTERNAL_URL is required"},
		"relative cache":      {"FILE_CACHE_DIR", "cache", "FILE_CACHE_DIR must be an absolute path"},
		"cache bytes":         {"FILE_CACHE_BYTES", "0", "FILE_CACHE_BYTES must be positive"},
		"core timeout":        {"FILE_CORE_TIMEOUT", "-1s", "FILE_CORE_TIMEOUT must be positive"},
		"port":                {"FILE_PORT", "70000", "FILE_PORT must be a valid port"},
	} {
		t.Run(name, func(t *testing.T) {
			setFileServeEnv(t)
			t.Setenv(tc.key, tc.value)
			_, err := LoadFile()
			require.ErrorContains(t, err, tc.want)
		})
	}
}
