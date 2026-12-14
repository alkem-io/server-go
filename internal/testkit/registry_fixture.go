package testkit

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/migrations"
)

// TestPoolProbe is installed by the adapter's plan-guard test before any test starts.
var TestPoolProbe func(*testing.T, *pgxpool.Config, bool)
var TestDatabaseSetup func(context.Context, *pgx.Conn, string) error

// integrationPool is the pool of a test database. It opens one connection up front, not the sixteen a serving Core
// keeps warm: every test has its own database, so the floor multiplies by the tests that run at once.
func integrationPool() (*pgxpool.Config, error) {
	cfg, err := config.IntegrationDB().PoolConfig()
	if err == nil {
		cfg.MinConns = 1
	}
	return cfg, err
}

func PoolConfig(t *testing.T) (*pgxpool.Config, error) {
	cfg, err := integrationPool()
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

// RegistryDatabase isolates transient declarations from other packages' startup checks. It is a copy of one migrated
// template, so a test never runs the migration.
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
	configuration, err := integrationPool()
	require.NoError(t, err)
	maintenance := configuration.ConnConfig.Copy()
	maintenance.Database = "postgres"
	admin, err := pgx.ConnectConfig(ctx, maintenance)
	require.NoError(t, err)
	defer closeFixtureConnection(ctx, t, admin)
	template := ""
	if initialized {
		// A fixture that has to build the template does so outside the budget of its own copy.
		template = registryTemplate(ctx, t, admin, configuration)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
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
		statement += " TEMPLATE " + template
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

// registryTemplate names the migrated database that every RegistryDatabase copies. The name carries the migration
// fingerprint, so an edited migration gets a new template. A fixture that finds no template builds one; when fixtures
// build at once, the first rename publishes, and a failed rename is success once the name exists.
func registryTemplate(ctx context.Context, t *testing.T, admin *pgx.Conn, cfg *pgxpool.Config) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	fingerprint, err := migrations.Fingerprint()
	require.NoError(t, err)
	name := "registry_template_" + fingerprint[:16]
	published := func() (exists bool) {
		require.NoError(t, admin.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_database WHERE datname=$1)", name).Scan(&exists))
		return exists
	}
	if !published() {
		err := buildRegistryTemplate(ctx, t, admin, cfg, name)
		if err == nil {
			dropStaleRegistryTemplates(ctx, t, admin, name)
		} else if !published() {
			require.NoError(t, err)
		}
	}
	return pgx.Identifier{name}.Sanitize()
}

// dropStaleRegistryTemplates removes the templates of earlier migrations and the build databases that interrupted
// builds left, which otherwise pile up on a long-lived server. One that a session still uses is left for the next build.
func dropStaleRegistryTemplates(ctx context.Context, t *testing.T, admin *pgx.Conn, current string) {
	t.Helper()
	rows, err := admin.Query(ctx, `SELECT datname FROM pg_database
 WHERE (datname LIKE 'registry\_template\_%' OR datname LIKE 'registry\_build\_%') AND datname<>$1`, current)
	require.NoError(t, err)
	stale, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	for _, name := range stale {
		_, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize())
		var refused *pgconn.PgError
		if errors.As(err, &refused) && refused.Code == "55006" {
			continue
		}
		require.NoError(t, err)
	}
}

// buildRegistryTemplate migrates a build database and publishes it under name only once it is closed to connections,
// so a published name is always a complete template that no session can hold open. The deferred drop removes a build
// that did not publish.
func buildRegistryTemplate(ctx context.Context, t *testing.T, admin *pgx.Conn, cfg *pgxpool.Config, name string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	build := cfg.Copy()
	build.ConnConfig.Database = "registry_build_" + uuid.NewString()
	// Copies of an analysed template plan differently from a fresh database. The migration sessions therefore never
	// report the seed inserts, which keeps autoanalyze away from the template.
	build.ConnConfig.RuntimeParams["track_counts"] = "off"
	building := pgx.Identifier{build.ConnConfig.Database}.Sanitize()
	_, err := admin.Exec(ctx, "CREATE DATABASE "+building)
	require.NoError(t, err)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, err := admin.Exec(cleanup, "DROP DATABASE IF EXISTS "+building+" WITH (FORCE)")
		require.NoError(t, err)
	}()
	pool, err := pgxpool.NewWithConfig(ctx, build)
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, migrations.Up(ctx, pool))
	pool.Close()
	_, err = admin.Exec(ctx, "ALTER DATABASE "+building+" ALLOW_CONNECTIONS false")
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "ALTER DATABASE "+building+" RENAME TO "+pgx.Identifier{name}.Sanitize())
	return err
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
