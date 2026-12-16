package main

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

func TestDatabaseRuntimeRejectsJITOn(t *testing.T) {
	// Serial: opens the shard's database server directly.
	require.NotEmpty(t, config.IntegrationDatabaseURL(), "DATABASE_URL required")
	ctx := context.Background()
	settingsTimeout := config.IntegrationDB().TransactionTimeout
	settings, err := config.IntegrationDB().PoolConfig()
	require.NoError(t, err)
	pool, err := pgxpool.NewWithConfig(ctx, settings)
	require.NoError(t, err)
	require.NoError(t, assertDatabaseRuntime(ctx, pool, settingsTimeout))
	pool.Close()
	settings.ConnConfig.RuntimeParams["jit"] = "on"
	pool, err = pgxpool.NewWithConfig(ctx, settings)
	require.NoError(t, err)
	require.ErrorContains(t, assertDatabaseRuntime(ctx, pool, settingsTimeout), "jit must be off")
	pool.Close()
	settings.ConnConfig.RuntimeParams["jit"], settings.ConnConfig.RuntimeParams["plan_cache_mode"] = "off", "auto"
	pool, err = pgxpool.NewWithConfig(ctx, settings)
	require.NoError(t, err)
	require.ErrorContains(t, assertDatabaseRuntime(ctx, pool, settingsTimeout), "plan_cache_mode must be force_generic_plan")
	pool.Close()
	require.ErrorContains(t, assertDatabaseRuntime(ctx, pool, settingsTimeout), "database runtime")
}

func TestDatabaseRuntimeRejectsAServerThatDoesNotEnforceTheConfiguredTimeout(t *testing.T) {
	// Serial: opens the shard's database server directly.
	require.NotEmpty(t, config.IntegrationDatabaseURL(), "DATABASE_URL required")
	ctx := context.Background()
	settings, err := config.IntegrationDB().PoolConfig()
	require.NoError(t, err)
	pool, err := pgxpool.NewWithConfig(ctx, settings)
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, assertDatabaseRuntime(ctx, pool, config.IntegrationDB().TransactionTimeout))
	require.ErrorContains(t, assertDatabaseRuntime(ctx, pool, time.Second), "transaction_timeout must be 1s")
	settings.ConnConfig.RuntimeParams["transaction_timeout"] = "0"
	unbounded, err := pgxpool.NewWithConfig(ctx, settings)
	require.NoError(t, err)
	defer unbounded.Close()
	require.ErrorContains(t, assertDatabaseRuntime(ctx, unbounded, config.IntegrationDB().TransactionTimeout), "transaction_timeout must be")
}

func TestOpenDatabaseRejectsInvalidStartup(t *testing.T) {
	// Serial: opens the shard's database server directly.
	_, err := openDatabase(context.Background(), config.DB{URL: "://invalid", TransactionTimeout: time.Minute})
	require.ErrorContains(t, err, "db config")
	require.NotEmpty(t, config.IntegrationDatabaseURL(), "DATABASE_URL required")
	db := config.IntegrationDB()
	db.PoolMax = 1
	_, err = openDatabase(context.Background(), db)
	require.ErrorContains(t, err, "DATABASE_POOL_MAX must be at least 2")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = openDatabase(ctx, config.IntegrationDB())
	require.ErrorContains(t, err, "database runtime")
}

func TestOpenDatabaseVerifiesTheMigratedDatabaseWithoutInitializing(t *testing.T) {
	// Serial: opens the shard's database server directly.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	empty := testkit.EmptyDatabase(t)
	connection, err := url.Parse(config.IntegrationDatabaseURL())
	require.NoError(t, err)
	connection.Path = "/" + empty.Config().ConnConfig.Database
	database := config.DB{URL: connection.String(), TransactionTimeout: 30 * time.Second}
	expected, err := migrations.Fingerprint()
	require.NoError(t, err)
	pool, err := openDatabase(context.Background(), database)
	if pool != nil {
		t.Cleanup(pool.Close)
	}
	require.Nil(t, pool)
	require.ErrorContains(t, err, "db readiness")
	require.ErrorContains(t, err, "fingerprint mismatch")
	var objects int
	require.NoError(t, empty.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relnamespace='public'::regnamespace`).Scan(&objects))
	require.Zero(t, objects, "core startup requires an explicitly migrated database")
	require.NoError(t, migrations.Up(ctx, empty), "only the explicit privileged migration path initializes the fixture")
	var before, after int
	require.NoError(t, empty.QueryRow(ctx, `SELECT count(*) FROM entity`).Scan(&before))
	pool, err = openDatabase(context.Background(), database)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, empty.QueryRow(ctx, `SELECT count(*) FROM entity`).Scan(&after))
	require.Equal(t, before, after)
	for _, fixture := range []struct{ name, stamp string }{{"stale", "stale-startup-seed"}, {"missing", ""}} {
		t.Run(fixture.name, func(t *testing.T) {
			_, err := empty.Exec(ctx, `COMMENT ON SCHEMA public IS NULL`)
			require.NoError(t, err)
			if fixture.stamp != "" {
				_, err = empty.Exec(ctx, `COMMENT ON SCHEMA public IS 'stale-startup-seed'`)
				require.NoError(t, err)
			}
			refused, err := openDatabase(context.Background(), database)
			if refused != nil {
				refused.Close()
			}
			require.Nil(t, refused, "a refused schema cannot reach service construction")
			require.ErrorContains(t, err, "db readiness")
			require.ErrorContains(t, err, "live=\""+fixture.stamp+"\"")
			require.ErrorContains(t, err, expected)
			require.NoError(t, empty.QueryRow(ctx, `SELECT count(*) FROM entity`).Scan(&after))
			require.Equal(t, before, after, "startup must not replace or reseed an incompatible database")
		})
	}
}

// The core pool keeps two connections that hold the authorization types across idle periods: the first request after
// a quiet spell neither connects nor loads a type.
func TestOpenDatabaseKeepsWarmConnectionsAfterIdle(t *testing.T) {
	// Serial: opens the shard's database server directly.
	require.NotEmpty(t, config.IntegrationDatabaseURL(), "DATABASE_URL required")
	settings, err := config.IntegrationDB().PoolConfig()
	require.NoError(t, err)
	connection, err := url.Parse(settings.ConnString())
	require.NoError(t, err)
	query := connection.Query()
	query.Set("pool_max_conn_idle_time", "50ms")
	query.Set("pool_health_check_period", "50ms")
	connection.RawQuery = query.Encode()
	pool, err := openDatabase(t.Context(), config.DB{URL: connection.String(), TransactionTimeout: config.IntegrationDB().TransactionTimeout})
	require.NoError(t, err)
	defer pool.Close()
	time.Sleep(300 * time.Millisecond) // several idle timeouts and health checks pass
	require.Eventually(t, func() bool { return pool.Stat().IdleConns() >= 2 }, 5*time.Second, 20*time.Millisecond)
	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	_, loaded := conn.Conn().TypeMap().TypeForName("public._authz_demand")
	require.True(t, loaded, "a warm connection holds the authorization types")
}

// Core is ready only after the pool's whole floor is open and prepared: when openDatabase
// returns every connection is there, and each holds the hot statements with their generic plans, so no request opens a
// connection or plans the page statement (fresh about 50 ms here, the timer's 96 ms, about 0.6 s on the Pi).
func TestOpenDatabasePreparesItsWholeFloorBeforeReady(t *testing.T) {
	// Serial: opens the shard's database server directly.
	require.NotEmpty(t, config.IntegrationDatabaseURL(), "DATABASE_URL required")
	pool, err := openDatabase(t.Context(), config.IntegrationDB())
	require.NoError(t, err)
	defer pool.Close()
	floor := pool.Config().MinConns // the floor's rule is TestDatabasePoolDeclaresItsRuntime's
	require.Equal(t, floor, pool.Stat().TotalConns(), "the whole floor is open when core becomes ready")
	conns := make([]*pgxpool.Conn, 0, floor)
	defer func() {
		for _, conn := range conns {
			conn.Release()
		}
	}()
	for range floor {
		conn, err := pool.Acquire(t.Context())
		require.NoError(t, err)
		conns = append(conns, conn)
		typ, present := conn.Conn().TypeMap().TypeForName("public._authz_demand")
		require.True(t, present)
		first, present := conns[0].Conn().TypeMap().TypeForName("public._authz_demand")
		require.True(t, present)
		require.Same(t, first, typ, "the prepared connections share the pool's codec definitions")
		var prepared, planned int
		require.NoError(t, conn.QueryRow(t.Context(), `SELECT count(*),count(*) FILTER (WHERE generic_plans>0 AND custom_plans=0)
 FROM pg_prepared_statements WHERE split_part(statement,' ',3) IN ('ReadRouteResolution','ReadSubtreePage','ReadActorAccounts','GraphSpacePlans',
 'GraphSpaceBodies','MembershipInviteDirectory')`).Scan(&prepared, &planned))
		require.Equal(t, 6, prepared, "every connection prepared the hot statements")
		require.Equal(t, 6, planned, "each with its generic plan")
	}
	require.Equal(t, floor, pool.Stat().TotalConns(), "no request had to open one")
}
