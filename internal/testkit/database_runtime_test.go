package testkit

import (
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
)

func TestFixturePoolsApplyConfiguredRuntimeOnEveryConnection(t *testing.T) {
	require.NotEmpty(t, config.IntegrationDatabaseURL(), "DATABASE_URL required")
	connection, err := url.Parse(config.IntegrationDatabaseURL())
	require.NoError(t, err)
	query := connection.Query()
	query.Set("jit", "on")
	query.Set("transaction_timeout", "0")
	connection.RawQuery = query.Encode()
	t.Setenv("DATABASE_URL", connection.String())
	t.Setenv("PGOPTIONS", "")
	expected, err := config.IntegrationDB().PoolConfig()
	require.NoError(t, err)

	for name, create := range map[string]func(*testing.T) *pgxpool.Pool{
		"root":           Database,
		"empty":          EmptyDatabase,
		"registry clone": RegistryDatabase,
		"copied clone configuration": func(t *testing.T) *pgxpool.Pool {
			t.Helper()
			source := RegistryDatabase(t)
			settings := source.Config().Copy()
			settings.MaxConns = 1
			pool, err := pgxpool.NewWithConfig(t.Context(), settings)
			require.NoError(t, err)
			t.Cleanup(pool.Close)
			require.Equal(t, source.Config().ConnConfig.Database, pool.Config().ConnConfig.Database)
			return pool
		},
	} {
		t.Run(name, func(t *testing.T) {
			pool := create(t)
			if name == "root" {
				require.Equal(t, expected.ConnConfig.Database, pool.Config().ConnConfig.Database)
			} else {
				require.NotEqual(t, expected.ConnConfig.Database, pool.Config().ConnConfig.Database, "a private fixture must not target the root database")
			}
			first := checkFixtureConnectionRuntime(t, pool, expected)
			second := checkFixtureConnectionRuntime(t, pool, expected)
			require.NotEqual(t, first, second, "a replacement physical connection must inherit the same runtime")
		})
	}
}

func checkFixtureConnectionRuntime(t *testing.T, pool *pgxpool.Pool, expected *pgxpool.Config) uint32 {
	t.Helper()
	connection, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer connection.Release()
	var jit string
	var target string
	var timeout int64
	require.NoError(t, connection.QueryRow(t.Context(), `SELECT current_database(),current_setting('jit'),
 (extract(epoch FROM current_setting('transaction_timeout')::interval)*1000)::bigint`).Scan(&target, &jit, &timeout))
	require.Equal(t, pool.Config().ConnConfig.Database, target)
	require.Equal(t, expected.ConnConfig.RuntimeParams["jit"], jit)
	require.Equal(t, config.IntegrationDB().TransactionTimeout.Milliseconds(), timeout)
	pid := connection.Conn().PgConn().PID()
	require.NoError(t, connection.Conn().Close(t.Context()))
	return pid
}
