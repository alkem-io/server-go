package testkit

import (
	"context"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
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

func TestRegistryDatabaseCopiesATemplateWithoutPlannerStatistics(t *testing.T) {
	var hasStats bool
	require.NoError(t, RegistryDatabase(t).QueryRow(t.Context(), registryPlannerStats).Scan(&hasStats))
	require.False(t, hasStats, "a fixture must plan like a freshly migrated database")
}

func TestRegistryTemplateBuildKeepsSeedOutOfAutoanalyzeAndRefusesStatistics(t *testing.T) {
	cfg, admin := registryTemplateAdmin(t)
	name := "registry_template_test_" + uuid.NewString()
	t.Cleanup(func() {
		_, err := admin.Exec(context.WithoutCancel(t.Context()), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		require.NoError(t, err)
	})
	require.NoError(t, buildRegistryTemplate(t.Context(), t, admin, cfg, name, func(pool *pgxpool.Pool) {
		var changes int64
		require.NoError(t, pool.QueryRow(t.Context(), "SELECT COALESCE(sum(n_mod_since_analyze),0) FROM pg_stat_user_tables").Scan(&changes))
		require.Zero(t, changes, "the seed must leave no changes for autoanalyze to count")
	}))
	var open bool
	require.NoError(t, admin.QueryRow(t.Context(), "SELECT datallowconn FROM pg_database WHERE datname=$1", name).Scan(&open))
	require.False(t, open, "a published template must be closed to connections")

	refused := "registry_template_test_" + uuid.NewString()
	err := buildRegistryTemplate(t.Context(), t, admin, cfg, refused, func(pool *pgxpool.Pool) {
		_, err := pool.Exec(t.Context(), "ANALYZE public.attribute_type")
		require.NoError(t, err)
	})
	require.ErrorContains(t, err, "contains planner statistics")
	var published bool
	require.NoError(t, admin.QueryRow(t.Context(), "SELECT EXISTS(SELECT FROM pg_database WHERE datname=$1)", refused).Scan(&published))
	require.False(t, published, "a rejected database must not be published")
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
