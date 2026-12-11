package testkit

import (
	"net/url"
	"testing"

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

func TestRegistryDatabaseStartsWithoutPlannerStatistics(t *testing.T) {
	var analysed int
	require.NoError(t, RegistryDatabase(t).QueryRow(t.Context(), `SELECT (SELECT count(*) FROM pg_stats WHERE schemaname='public')
 +(SELECT count(*) FROM pg_class WHERE relnamespace='public'::regnamespace AND relkind='r' AND reltuples<>-1)`).Scan(&analysed))
	require.Zero(t, analysed, "a fixture must not inherit the statistics autovacuum gathered on the template")
}
