package config

import (
	"math"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDatabasePoolDeclaresItsRuntime(t *testing.T) {
	settings, err := (DB{URL: "postgres://localhost/test?jit=on&plan_cache_mode=auto", TransactionTimeout: time.Second, PoolMax: 32, PoolMin: 16}).PoolConfig()
	require.NoError(t, err)
	require.Equal(t, "off", settings.ConnConfig.RuntimeParams["jit"])
	require.Equal(t, "force_generic_plan", settings.ConnConfig.RuntimeParams["plan_cache_mode"])
	require.EqualValues(t, 32, settings.MaxConns, "DATABASE_POOL_MAX sets the ceiling")
	require.EqualValues(t, 16, settings.MinConns, "DATABASE_POOL_MIN connections stay open and prepared")
	require.Equal(t, time.Hour, settings.MaxConnLifetime, "shared DB consumers keep pgx's limits")
	require.Equal(t, 30*time.Minute, settings.MaxConnIdleTime)
	small, err := (DB{URL: "postgres://localhost/test", TransactionTimeout: time.Second, PoolMax: 3, PoolMin: 16}).PoolConfig()
	require.NoError(t, err)
	require.EqualValues(t, 3, small.MinConns, "the floor never passes the ceiling")
	_, err = (DB{URL: "postgres://localhost/test", TransactionTimeout: time.Second, PoolMax: 1, PoolMin: 1}).PoolConfig()
	require.Error(t, err)
	_, err = (DB{URL: "://invalid", TransactionTimeout: time.Second, PoolMax: 32, PoolMin: 16}).PoolConfig()
	require.Error(t, err)
}

func TestCoreDatabasePoolRetainsPreparedConnections(t *testing.T) {
	spacesCoreEnvironment(t)
	t.Setenv("ALKEMIO_CONFIG_PATH", "")
	for _, key := range []string{"DATABASE_POOL_MAX", "DATABASE_POOL_MIN", "DATABASE_POOL_MAX_LIFETIME", "DATABASE_POOL_MAX_IDLE"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	previous := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	for _, test := range []struct{ cpus, size int }{{1, 4}, {2, 8}, {4, 16}, {8, 16}} {
		runtime.GOMAXPROCS(test.cpus)
		cfg, err := LoadCore()
		require.NoError(t, err)
		pool, err := cfg.DB.PoolConfig()
		require.NoError(t, err)
		require.EqualValues(t, test.size, pool.MaxConns)
		require.Equal(t, pool.MaxConns, pool.MinConns)
		require.Zero(t, pool.MaxConnLifetime)
		require.Zero(t, pool.MaxConnLifetimeJitter)
		require.Equal(t, time.Duration(math.MaxInt64), pool.MaxConnIdleTime)
		require.Positive(t, pool.HealthCheckPeriod)
	}

	t.Setenv("DATABASE_POOL_MAX", "8")
	t.Setenv("DATABASE_POOL_MAX_IDLE", "45m")
	cfg, err := LoadCore()
	require.NoError(t, err)
	pool, err := cfg.DB.PoolConfig()
	require.NoError(t, err)
	require.EqualValues(t, 8, pool.MaxConns)
	require.Equal(t, pool.MaxConns, pool.MinConns, "the floor follows a ceiling override")
	require.Equal(t, 45*time.Minute, pool.MaxConnIdleTime)

	t.Setenv("DATABASE_POOL_MAX", "20")
	t.Setenv("DATABASE_POOL_MIN", "6")
	cfg, err = LoadCore()
	require.NoError(t, err)
	pool, err = cfg.DB.PoolConfig()
	require.NoError(t, err)
	require.EqualValues(t, 20, pool.MaxConns)
	require.EqualValues(t, 6, pool.MinConns)
}
