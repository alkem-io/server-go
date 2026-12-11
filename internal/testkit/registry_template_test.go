package testkit

import (
	"context"
	"errors"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/migrations"
)

func TestRegistryDatabaseFixturesAreStampedAndIsolated(t *testing.T) {
	first := RegistryDatabase(t)
	var original string
	require.NoError(t, first.QueryRow(t.Context(), `SELECT display_name FROM profile WHERE entity_id=platform_id()`).Scan(&original))
	_, err := first.Exec(t.Context(), `UPDATE profile SET display_name='Only the first fixture' WHERE entity_id=platform_id()`)
	require.NoError(t, err)
	connection, err := url.Parse(config.IntegrationDatabaseURL())
	require.NoError(t, err)
	connection.Path = "/" + first.Config().ConnConfig.Database
	t.Setenv("DATABASE_URL", connection.String())
	second := RegistryDatabase(t)
	require.NotEqual(t, first.Config().ConnConfig.Database, second.Config().ConnConfig.Database)
	var untouched string
	require.NoError(t, second.QueryRow(t.Context(), `SELECT display_name FROM profile WHERE entity_id=platform_id()`).Scan(&untouched))
	require.Equal(t, original, untouched, "a fixture's changes must not enter another fixture")
	RequireSchema(t, t.Context(), first)
	RequireSchema(t, t.Context(), second)
}

const registryPlannerStats = `SELECT EXISTS (
 SELECT FROM pg_class c LEFT JOIN pg_statistic s ON s.starelid=c.oid
 WHERE c.relnamespace='public'::regnamespace AND c.relkind IN ('r','p','m')
 AND (c.reltuples<>-1 OR c.relpages<>0 OR s.starelid IS NOT NULL)
) OR EXISTS (
 SELECT FROM pg_statistic_ext e JOIN pg_statistic_ext_data d ON d.stxoid=e.oid
 WHERE e.stxnamespace='public'::regnamespace
)`

// CI invokes this test in job setup to provision a template before starting package tests.
func TestRegistryTemplateBuild(t *testing.T) {
	cfg, admin := registryTemplateAdmin(t)
	if name := os.Getenv("TESTKIT_PROVISION_REGISTRY_TEMPLATE"); name != "" {
		require.NoError(t, buildRegistryTemplate(t, admin, cfg, name, nil))
		return
	}

	name := "registry_template_test_" + uuid.NewString()
	t.Cleanup(func() {
		_, err := admin.Exec(context.WithoutCancel(t.Context()), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		require.NoError(t, err)
	})
	require.NoError(t, buildRegistryTemplate(t, admin, cfg, name, func(ctx context.Context, pool *pgxpool.Pool) {
		var counts string
		require.NoError(t, pool.QueryRow(ctx, "SHOW track_counts").Scan(&counts))
		require.Equal(t, "off", counts, "the migration must not report seed inserts to autoanalyze")
		var changes int64
		require.NoError(t, pool.QueryRow(ctx, "SELECT COALESCE(sum(n_mod_since_analyze),0) FROM pg_stat_user_tables").Scan(&changes))
		require.Zero(t, changes, "the seed must leave no changes for autoanalyze to count")
		_, err := pool.Exec(ctx, "CREATE TABLE registry_template_marker(id integer)")
		require.NoError(t, err)
	}))
	t.Setenv("TESTKIT_REGISTRY_TEMPLATE", "")
	var hasMarker bool
	const marker = "SELECT to_regclass('registry_template_marker') IS NOT NULL"
	require.NoError(t, RegistryDatabase(t).QueryRow(t.Context(), marker).Scan(&hasMarker))
	require.False(t, hasMarker, "default fixtures must migrate their own database")

	t.Setenv("TESTKIT_REGISTRY_TEMPLATE", name)
	clone := RegistryDatabase(t)
	require.NoError(t, clone.QueryRow(t.Context(), marker).Scan(&hasMarker))
	require.True(t, hasMarker, "the job must explicitly select its provisioned template")
	var hasStats bool
	require.NoError(t, clone.QueryRow(t.Context(), registryPlannerStats).Scan(&hasStats))
	require.False(t, hasStats, "the clone must start without planner statistics")
}

func TestRegistryTemplateRejectsOpenOrAnalysedSource(t *testing.T) {
	cfg, admin := registryTemplateAdmin(t)
	open := EmptyDatabase(t).Config().ConnConfig.Database
	_, err := registryTemplate(t.Context(), admin, open)
	require.ErrorContains(t, err, "still allows connections")

	name := "registry_template_test_" + uuid.NewString()
	err = buildRegistryTemplate(t, admin, cfg, name, func(ctx context.Context, pool *pgxpool.Pool) {
		_, err := pool.Exec(ctx, "ANALYZE public.attribute_type")
		require.NoError(t, err)
	})
	require.ErrorContains(t, err, "contains planner statistics")
	_, err = registryTemplate(t.Context(), admin, name)
	require.ErrorIs(t, err, pgx.ErrNoRows, "a rejected database must not be published")
}

func registryTemplateAdmin(t *testing.T) (*pgxpool.Config, *pgx.Conn) {
	t.Helper()
	cfg, err := config.IntegrationDB().PoolConfig()
	require.NoError(t, err)
	maintenance := cfg.ConnConfig.Copy()
	maintenance.Database = "postgres"
	admin, err := pgx.ConnectConfig(t.Context(), maintenance)
	require.NoError(t, err)
	t.Cleanup(func() { closeFixtureConnection(t.Context(), t, admin) })
	return cfg, admin
}

func buildRegistryTemplate(t *testing.T, admin *pgx.Conn, cfg *pgxpool.Config, name string, afterMigration func(context.Context, *pgxpool.Pool)) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	build := cfg.Copy()
	build.ConnConfig.Database = "registry_build_" + uuid.NewString()
	// The migration sessions never report seed inserts to the statistics collector.
	build.ConnConfig.RuntimeParams["track_counts"] = "off"
	building := pgx.Identifier{build.ConnConfig.Database}.Sanitize()
	_, err := admin.Exec(ctx, "CREATE DATABASE "+building)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, err := admin.Exec(cleanup, "DROP DATABASE IF EXISTS "+building+" WITH (FORCE)")
		require.NoError(t, err)
	})
	pool, err := pgxpool.NewWithConfig(ctx, build)
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, migrations.Up(ctx, pool))
	if afterMigration != nil {
		afterMigration(ctx, pool)
	}
	var hasStats bool
	require.NoError(t, pool.QueryRow(ctx, registryPlannerStats).Scan(&hasStats))
	if hasStats {
		return errors.New("registry template contains planner statistics")
	}
	pool.Close()
	_, err = admin.Exec(ctx, "ALTER DATABASE "+building+" ALLOW_CONNECTIONS false")
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "ALTER DATABASE "+building+" RENAME TO "+pgx.Identifier{name}.Sanitize())
	return err
}
