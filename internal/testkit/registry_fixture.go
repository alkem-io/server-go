package testkit

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/migrations"
)

// TestPoolProbe is installed by the adapter's plan-guard test before any test starts.
var TestPoolProbe func(*testing.T, *pgxpool.Config, bool)
var TestDatabaseSetup func(context.Context, *pgx.Conn, string) error

func PoolConfig(t *testing.T) (*pgxpool.Config, error) {
	cfg, err := config.IntegrationDB().PoolConfig()
	if err == nil && TestPoolProbe != nil {
		TestPoolProbe(t, cfg, false)
	}
	return cfg, err
}

func Database(t *testing.T) *pgxpool.Pool {
	t.Helper()
	require.NotEmpty(t, config.IntegrationDatabaseURL(), "DATABASE_URL required")
	configuration, err := PoolConfig(t)
	require.NoError(t, err)
	pool, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	RequireSchema(t, t.Context(), pool)
	return pool
}

// RegistryDatabase isolates transient declarations from other packages' startup checks.
func RegistryDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return fixtureDatabase(t.Context(), t, true)
}

func RequireSchema(t *testing.T, ctx context.Context, pool migrations.SchemaReader) {
	t.Helper()
	require.NoError(t, migrations.Check(ctx, pool))
}

func EmptyDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return fixtureDatabase(t.Context(), t, false)
}

func fixtureDatabase(ctx context.Context, t *testing.T, initialized bool) *pgxpool.Pool {
	t.Helper()
	url := config.IntegrationDatabaseURL()
	require.NotEmpty(t, url, "DATABASE_URL required")
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	configuration, err := config.IntegrationDB().PoolConfig()
	require.NoError(t, err)
	maintenance := configuration.ConnConfig.Copy()
	maintenance.Database = "postgres"
	admin, err := pgx.ConnectConfig(ctx, maintenance)
	require.NoError(t, err)
	defer closeFixtureConnection(ctx, t, admin)
	name := "registry_fixture_" + uuid.New().String()
	quoted := pgx.Identifier{name}.Sanitize()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		connection, err := pgx.ConnectConfig(cleanup, maintenance)
		require.NoError(t, err)
		defer closeFixtureConnection(cleanup, t, connection)
		_, err = connection.Exec(cleanup, "DROP DATABASE IF EXISTS "+quoted+" WITH (FORCE)")
		require.NoError(t, err)
	})
	statement := "CREATE DATABASE " + quoted
	if initialized {
		statement += " TEMPLATE " + registryTemplate(ctx, t, admin, configuration)
	}
	_, err = admin.Exec(ctx, statement)
	require.NoError(t, err)
	configuration.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	if initialized {
		RequireSchema(t, ctx, pool)
	}
	if TestPoolProbe != nil {
		// The probe observes serving statements. Migration DDL and its seed batch use the original pool.
		pool.Close()
		require.NoError(t, TestDatabaseSetup(ctx, admin, quoted))
		TestPoolProbe(t, configuration, true)
		pool, err = pgxpool.NewWithConfig(ctx, configuration)
		require.NoError(t, err)
		t.Cleanup(pool.Close)
	}
	return pool
}

// registryTemplate names a migrated database that every initialized fixture on this PostgreSQL is copied from.
// Applying the migration takes about half a second and copying its result a few hundredths. The name carries the
// migration fingerprint, so a changed migration gets a template of its own, and the advisory lock lets test
// binaries that start together build it once. Nothing connects to a template after it is made: PostgreSQL
// refuses to copy a database that has sessions.
func registryTemplate(ctx context.Context, t *testing.T, admin *pgx.Conn, configuration *pgxpool.Config) string {
	t.Helper()
	fingerprint, err := migrations.Fingerprint()
	require.NoError(t, err)
	name := "registry_template_" + fingerprint[:16] // an identifier holds 63 bytes
	quoted := pgx.Identifier{name}.Sanitize()
	const lock = "SELECT pg_advisory_lock(hashtextextended('registry_template',0))"
	_, err = admin.Exec(ctx, lock)
	require.NoError(t, err)
	defer func() {
		_, err := admin.Exec(ctx, strings.Replace(lock, "pg_advisory_lock", "pg_advisory_unlock", 1))
		require.NoError(t, err)
	}()
	var exists bool
	require.NoError(t, admin.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_database WHERE datname=$1)", name).Scan(&exists))
	if exists {
		return quoted
	}
	// Built under another name and renamed when complete, so an interrupted build is never taken for a template.
	building := pgx.Identifier{name + "_building"}.Sanitize()
	_, err = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+building+" WITH (FORCE)")
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "CREATE DATABASE "+building)
	require.NoError(t, err)
	own := configuration.Copy()
	own.ConnConfig.Database = name + "_building"
	pool, err := pgxpool.NewWithConfig(ctx, own)
	require.NoError(t, err)
	err = migrations.Up(ctx, pool)
	pool.Close()
	require.NoError(t, err)
	// Autovacuum analyses a table once enough of its rows have changed, and the seed rows are enough. A copy would
	// then carry planner statistics that a freshly migrated database lacks, and plans would depend on the age of
	// the template. With the change counts back at zero, written once the migration's own session has reported
	// its counts and gone, autovacuum has no reason to touch the template.
	session, err := pgx.ConnectConfig(ctx, own.ConnConfig.Copy())
	require.NoError(t, err)
	_, err = session.Exec(ctx, `DO $$ BEGIN
 WHILE EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid()) LOOP
  PERFORM pg_sleep(0.01); PERFORM pg_stat_clear_snapshot();
 END LOOP;
 PERFORM pg_stat_reset();
END $$`)
	closeFixtureConnection(ctx, t, session)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "ALTER DATABASE "+building+" RENAME TO "+quoted)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "ALTER DATABASE "+quoted+" ALLOW_CONNECTIONS false")
	require.NoError(t, err)
	return quoted
}

func closeFixtureConnection(ctx context.Context, t *testing.T, connection *pgx.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	require.NoError(t, connection.Close(ctx))
}

func DeclareOutbox(t *testing.T, ctx context.Context, pool *pgxpool.Pool, capability, class string, replay bool, kinds ...string) kind.Mirror {
	t.Helper()
	mirror := kind.GeneratedMirror()
	mirror.AttributeTypes = slices.Clone(mirror.AttributeTypes)
	for _, event := range kinds {
		namespace, name, ok := strings.Cut(event, ".")
		require.True(t, ok)
		_, err := pool.Exec(ctx, `INSERT INTO attribute_type(namespace,name,kind,governs,value_schema,options)
            VALUES($1,$2,'outbox','payload','{"type":"object"}',jsonb_build_object('destination','fixture','owner','fixture','bindings',
              jsonb_build_object($3::text,jsonb_build_object('owner','fixture','handler','fixture','template_scope','construction','class',$4::text,'replay',$5::boolean,'retention','1d'))))
            ON CONFLICT(namespace,name) DO UPDATE SET options=jsonb_set(attribute_type.options,'{bindings}',excluded.options->'bindings')`, namespace, name, capability, class, replay)
		require.NoError(t, err)
		if !slices.ContainsFunc(mirror.AttributeTypes, func(a kind.AttributeType) bool { return a.Namespace == namespace && a.Name == name }) {
			mirror.AttributeTypes = append(mirror.AttributeTypes, kind.AttributeType{Namespace: namespace, Name: name, Kind: "outbox", Governs: "payload"})
		}
	}
	return mirror
}
