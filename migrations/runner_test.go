package migrations_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

func TestInitializationFingerprintRefusesMissingAndChangedSeeds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	expected, err := migrations.Fingerprint()
	require.NoError(t, err)
	require.ErrorContains(t, migrations.Check(ctx, pool), expected)
	require.NoError(t, migrations.Up(ctx, pool))
	require.NoError(t, migrations.Check(ctx, pool))
	require.NoError(t, migrations.Up(ctx, pool), "a no-change run preserves the original initialization stamp")
	_, err = pool.Exec(ctx, `COMMENT ON SCHEMA public IS 'stale-seed'`)
	require.NoError(t, err)
	for _, check := range []func() error{func() error { return migrations.Check(ctx, pool) }, func() error { return migrations.Up(ctx, pool) }} {
		err := check()
		require.ErrorContains(t, err, "stale-seed")
		require.ErrorContains(t, err, expected)
	}
	var actual string
	require.NoError(t, pool.QueryRow(ctx, `SELECT obj_description('public'::regnamespace,'pg_namespace')`).Scan(&actual))
	require.Equal(t, "stale-seed", actual, "a migrated or no-change database cannot acquire a replacement stamp")
	_, err = pool.Exec(ctx, `COMMENT ON SCHEMA public IS NULL`)
	require.NoError(t, err)
	require.ErrorContains(t, migrations.Up(ctx, pool), `live=""`)
}

func TestInitializationRejectsAnUnstampedDirectDDLSeed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	ddl, err := migrations.FS.ReadFile("0001_initial.up.sql")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, string(ddl))
	require.NoError(t, err)
	require.ErrorContains(t, migrations.Up(ctx, pool), "fingerprint mismatch")
	var unstamped string
	require.NoError(t, pool.QueryRow(ctx, `SELECT coalesce(obj_description('public'::regnamespace,'pg_namespace'),'')`).Scan(&unstamped))
	expected, err := migrations.Fingerprint()
	require.NoError(t, err)
	require.NotEqual(t, expected, unstamped)
}

func TestInitializationStampAndDDLCommitTogether(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	_, err := pool.Exec(ctx, `CREATE SCHEMA migration_probe;
 CREATE FUNCTION migration_probe.refuse_comment() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'stamp refused'; END $$;
 CREATE EVENT TRIGGER refuse_migration_stamp ON ddl_command_end WHEN TAG IN ('COMMENT') EXECUTE FUNCTION migration_probe.refuse_comment();`)
	require.NoError(t, err)
	require.ErrorContains(t, migrations.Up(ctx, pool), "stamp refused")
	var absent bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('public.entity') IS NULL`).Scan(&absent))
	require.True(t, absent, "a stamp failure must roll back the initialized model")
	require.ErrorContains(t, migrations.Check(ctx, pool), "fingerprint mismatch")
}

func TestInitializationRequiresItsCallerDeadline(t *testing.T) {
	pool := testkit.EmptyDatabase(t)
	require.ErrorContains(t, migrations.Up(context.Background(), pool), "bounded context")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, migrations.Up(ctx, pool), context.Canceled)
}

func TestInitializationRefusesReadOnlyAndDirtyMigrationState(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	settings := pool.Config()
	settings.MinConns = 0
	settings.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	settings.ConnConfig.RuntimeParams["application_name"] = "migration-readonly-retirement"
	readOnly, err := pgxpool.NewWithConfig(ctx, settings)
	require.NoError(t, err)
	t.Cleanup(readOnly.Close)
	require.NoError(t, readOnly.Ping(ctx))
	require.ErrorContains(t, migrations.Up(ctx, readOnly), "read-only")
	require.Eventually(t, func() bool {
		var active int
		err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND application_name='migration-readonly-retirement'`).Scan(&active)
		return err == nil && active == 1
	}, time.Second, 10*time.Millisecond, "failed migration must release its private backend")
	require.NoError(t, migrations.Up(ctx, pool))
	_, err = pool.Exec(ctx, `UPDATE schema_migrations SET version=999, dirty=true`)
	require.NoError(t, err)
	var dirty migrate.ErrDirty
	require.ErrorAs(t, migrations.Up(ctx, pool), &dirty, "a dirty version no interrupted run could leave is refused, not repaired")
	require.Equal(t, "999/dirty", bookkeeping(ctx, t, pool))
	pool.Close()
	require.Error(t, migrations.Check(ctx, pool), "a closed fixture pool must not escape to another connection")
	require.Error(t, migrations.Up(ctx, pool), "initialization must not bypass a closed database dependency")
}

func TestInitializationCancellationInterruptsTheMigrationMetadataWait(t *testing.T) {
	setup, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	pool := testkit.EmptyDatabase(t)
	require.NoError(t, migrations.Up(setup, pool))
	holder, err := pool.Begin(setup)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback(context.Background()) }()
	_, err = holder.Exec(setup, `LOCK TABLE schema_migrations IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(setup, 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- migrations.Up(ctx, pool) }()
	require.Eventually(t, func() bool {
		var blocked bool
		err := pool.QueryRow(setup, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND $1::int=ANY(pg_blocking_pids(pid)))`, holder.Conn().PgConn().PID()).Scan(&blocked)
		return err == nil && blocked
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.Eventually(t, func() bool {
			var waiting bool
			err := pool.QueryRow(setup, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND $1::int=ANY(pg_blocking_pids(pid)))`, holder.Conn().PgConn().PID()).Scan(&waiting)
			return err == nil && !waiting
		}, 5*time.Second, 10*time.Millisecond, "canceled migration backend must retire while metadata holder remains")
	case <-time.After(time.Second):
		require.NoError(t, holder.Rollback(setup))
		t.Fatalf("canceled initialization waited for the metadata lock holder: %v", <-done)
	}
}

func TestInitializationRefusesWhenANewDatabaseConnectionIsDenied(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	require.NoError(t, migrations.Up(ctx, pool))
	role := "migration_" + uuid.NewString()
	quotedRole := pgx.Identifier{role}.Sanitize()
	database := pgx.Identifier{pool.Config().ConnConfig.Database}.Sanitize()
	_, err := pool.Exec(ctx, "CREATE ROLE "+quotedRole+" LOGIN PASSWORD 'migration-fixture'")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DROP ROLE "+quotedRole)
		require.NoError(t, err)
	})
	_, err = pool.Exec(ctx, "REVOKE CONNECT ON DATABASE "+database+" FROM PUBLIC; GRANT CONNECT ON DATABASE "+database+" TO "+quotedRole)
	require.NoError(t, err)
	settings := pool.Config()
	settings.ConnConfig.User, settings.ConnConfig.Password = role, "migration-fixture"
	existing, err := pgxpool.NewWithConfig(ctx, settings)
	require.NoError(t, err)
	t.Cleanup(existing.Close)
	var current string
	require.NoError(t, existing.QueryRow(ctx, `SELECT current_user`).Scan(&current))
	require.Equal(t, role, current)
	_, err = pool.Exec(ctx, "REVOKE CONNECT ON DATABASE "+database+" FROM "+quotedRole)
	require.NoError(t, err)
	require.NoError(t, migrations.Check(ctx, existing), "existing connection still reads the initialized stamp")
	require.ErrorContains(t, migrations.Up(ctx, existing), "permission denied for database")
}

func fixture(first, second string) fstest.MapFS {
	return fstest.MapFS{"0001_first.up.sql": {Data: []byte(first)}, "0002_second.up.sql": {Data: []byte(second)}}
}

func bookkeeping(ctx context.Context, t *testing.T, pool *pgxpool.Pool) (state string) {
	t.Helper()
	require.NoError(t, pool.QueryRow(ctx, `SELECT coalesce(string_agg(version||CASE WHEN dirty THEN '/dirty' ELSE '/clean' END, ','), '') FROM schema_migrations`).Scan(&state))
	return state
}

func tables(ctx context.Context, t *testing.T, pool *pgxpool.Pool) (names []string) {
	t.Helper()
	require.NoError(t, pool.QueryRow(ctx, `SELECT coalesce(array_agg(relname ORDER BY relname), '{}') FROM pg_class WHERE relnamespace='public'::regnamespace AND relkind='r'`).Scan(&names))
	return names
}

func TestFailedVersionLeavesNoObjectsAndCleanBookkeepingAndTheCorrectedRerunNeedsNoForce(t *testing.T) {
	first := "CREATE TABLE one(); "
	fixed := fixture(first, "CREATE TABLE two();")
	for name, broken := range map[string]struct {
		migrations              fstest.MapFS
		tables                  []string
		state, stamp, completed string
	}{
		"first":  {fixture("CREATE TABLE one(); SELECT 1/0;", "CREATE TABLE two();"), []string{"schema_migrations"}, "", "standard public schema", "2/clean"},
		"second": {fixture(first, "CREATE TABLE two(); SELECT 1/0;"), []string{"one", "schema_migrations"}, "1/clean", fmt.Sprintf("%x", sha256.Sum256([]byte(first))), "2/clean"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			pool := testkit.EmptyDatabase(t)
			require.ErrorContains(t, migrations.UpFrom(ctx, pool, broken.migrations), "division by zero")
			require.Equal(t, broken.tables, tables(ctx, t, pool), "the failed version's earlier statements are rolled back with it")
			require.Equal(t, broken.state, bookkeeping(ctx, t, pool))
			var stamp string
			require.NoError(t, pool.QueryRow(ctx, `SELECT coalesce(obj_description('public'::regnamespace,'pg_namespace'),'')`).Scan(&stamp))
			require.Equal(t, broken.stamp, stamp)
			require.NoError(t, migrations.UpFrom(ctx, pool, fixed))
			require.Equal(t, []string{"one", "schema_migrations", "two"}, tables(ctx, t, pool))
			require.Equal(t, broken.completed, bookkeeping(ctx, t, pool))
		})
	}
}

func TestKilledBackendConvergesOnRerunByTheStamp(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	settings := pool.Config()
	settings.ConnConfig.RuntimeParams["application_name"] = "migration-killed"
	migrating, err := pgxpool.NewWithConfig(ctx, settings)
	require.NoError(t, err)
	t.Cleanup(migrating.Close)
	const first = "CREATE TABLE one();"
	require.NoError(t, migrations.UpFrom(ctx, pool, fstest.MapFS{"0001_first.up.sql": {Data: []byte(first)}}))
	done := make(chan error, 1)
	go func() {
		done <- migrations.UpFrom(ctx, migrating, fixture(first, "CREATE TABLE two(); SELECT pg_sleep(60);"))
	}()
	var backend int
	require.Eventually(t, func() bool {
		err := pool.QueryRow(ctx, `SELECT pid FROM pg_stat_activity WHERE datname=current_database() AND application_name='migration-killed' AND state='active' AND query LIKE '%pg_sleep%'`).Scan(&backend)
		return err == nil
	}, 10*time.Second, 20*time.Millisecond)
	require.Equal(t, "1/clean", bookkeeping(ctx, t, pool), "an in-flight version publishes no dirty row")
	_, err = pool.Exec(ctx, "SELECT pg_terminate_backend($1)", backend)
	require.NoError(t, err)
	require.Error(t, <-done)
	require.Equal(t, "1/clean", bookkeeping(ctx, t, pool), "a killed backend leaves the previous version intact")
	require.Equal(t, []string{"one", "schema_migrations"}, tables(ctx, t, pool))
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(first))), schemaStamp(ctx, t, pool))
	fixed := fixture(first, "CREATE TABLE two();")
	require.NoError(t, migrations.UpFrom(ctx, pool, fixed))
	require.Equal(t, "2/clean", bookkeeping(ctx, t, pool))
	_, err = pool.Exec(ctx, `UPDATE schema_migrations SET dirty=true`)
	require.NoError(t, err)
	require.NoError(t, migrations.UpFrom(ctx, pool, fixed), "a commit whose acknowledgment was lost is proven by its stamp")
	require.Equal(t, "2/clean", bookkeeping(ctx, t, pool))
}

func TestVersionRecordFailureRollsBackBodyAndStamp(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	const first = "CREATE TABLE one();"
	require.NoError(t, migrations.UpFrom(ctx, pool, fstest.MapFS{"0001_first.up.sql": {Data: []byte(first)}}))
	before := schemaStamp(ctx, t, pool)
	_, err := pool.Exec(ctx, `ALTER TABLE schema_migrations ADD CONSTRAINT refuse_clean_two CHECK (version <> 2 OR dirty)`)
	require.NoError(t, err)
	next := fixture(first, "CREATE TABLE two();")
	require.ErrorContains(t, migrations.UpFrom(ctx, pool, next), "refuse_clean_two")
	require.Equal(t, []string{"one", "schema_migrations"}, tables(ctx, t, pool))
	require.Equal(t, "1/clean", bookkeeping(ctx, t, pool))
	require.Equal(t, before, schemaStamp(ctx, t, pool))
	_, err = pool.Exec(ctx, "ALTER TABLE schema_migrations DROP CONSTRAINT refuse_clean_two")
	require.NoError(t, err)
	require.NoError(t, migrations.UpFrom(ctx, pool, next))
	require.Equal(t, "2/clean", bookkeeping(ctx, t, pool))
}

func schemaStamp(ctx context.Context, t *testing.T, pool *pgxpool.Pool) (stamp string) {
	t.Helper()
	require.NoError(t, pool.QueryRow(ctx, `SELECT obj_description('public'::regnamespace,'pg_namespace')`).Scan(&stamp))
	return stamp
}

func TestReleasedSchemaUpgradesLikeAFreshDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	initial, err := migrations.FS.ReadFile("0001_initial.up.sql")
	require.NoError(t, err)
	upgraded, fresh := testkit.EmptyDatabase(t), testkit.EmptyDatabase(t)
	require.NoError(t, migrations.UpFrom(ctx, upgraded, fstest.MapFS{"0001_initial.up.sql": {Data: initial}}))
	require.Equal(t, "1/clean", bookkeeping(ctx, t, upgraded))
	require.ErrorContains(t, migrations.Check(ctx, upgraded), "fingerprint mismatch")
	require.NoError(t, migrations.Up(ctx, upgraded))
	require.NoError(t, migrations.Up(ctx, fresh))
	spaceAccess := func(pool *pgxpool.Pool) (fields string) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT read_field_privileges::text FROM public.entity_type_config WHERE entity_type='space'`).Scan(&fields))
		return fields
	}
	fields := spaceAccess(upgraded)
	require.Contains(t, fields, "(applicationForm,READ_META)")
	require.Contains(t, fields, "(membership,READ_META)")
	require.Equal(t, fields, spaceAccess(fresh))
	require.Equal(t, bookkeeping(ctx, t, fresh), bookkeeping(ctx, t, upgraded))
	require.NoError(t, migrations.Check(ctx, upgraded))
	require.NoError(t, migrations.Check(ctx, fresh))
}

func TestNewEnumLabelCanBeUsedByTheNextVersion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	initial := "CREATE TYPE status AS ENUM ('original'); CREATE TABLE thing (state status);"
	chain := fixture(initial, "ALTER TYPE status ADD VALUE 'added';")
	chain["0003_use_label.up.sql"] = &fstest.MapFile{Data: []byte("INSERT INTO thing VALUES ('added');")}
	upgraded, fresh := testkit.EmptyDatabase(t), testkit.EmptyDatabase(t)
	require.NoError(t, migrations.UpFrom(ctx, upgraded, fstest.MapFS{"0001_first.up.sql": chain["0001_first.up.sql"]}))
	for _, pool := range []*pgxpool.Pool{upgraded, fresh} {
		require.NoError(t, migrations.UpFrom(ctx, pool, chain))
		var label string
		require.NoError(t, pool.QueryRow(ctx, "SELECT state::text FROM thing").Scan(&label))
		require.Equal(t, "added", label)
		require.Equal(t, "3/clean", bookkeeping(ctx, t, pool))
	}
}

// A statement PostgreSQL cannot run inside a transaction block fails loudly: there is no escape hatch from the version's
// transaction, and the failed version leaves nothing behind and clean bookkeeping.
func TestStatementThatCannotRunInATransactionFailsLoudlyWithCleanBookkeeping(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	err := migrations.UpFrom(ctx, pool, fixture("CREATE TABLE one(id int); CREATE INDEX CONCURRENTLY one_id ON one(id);", "CREATE TABLE two();"))
	require.ErrorContains(t, err, "CONCURRENTLY")
	require.Equal(t, []string{"schema_migrations"}, tables(ctx, t, pool), "only the bookkeeping table remains")
	require.Equal(t, "", bookkeeping(ctx, t, pool))
}

// The driver must hand a body to PostgreSQL as ONE statement. With golang-migrate's MultiStatementEnabled it would split the
// body and run each part on its own, silently ending the implicit transaction: the part before a failure would commit.
func TestTheMigrationDriverRunsABodyAsOneStatement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	driver, stop, err := migrations.Driver(ctx, pool, 20*time.Second)
	require.NoError(t, err)
	defer func() {
		stop()
		require.NoError(t, driver.Close())
	}()
	require.Error(t, driver.Run(strings.NewReader("CREATE TABLE split(); SELECT 1/0;")))
	var created bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('public.split') IS NOT NULL`).Scan(&created))
	require.False(t, created, "the statement before the failure must roll back with it")
}

// The scan reads string literals the standard way, so the migration connection pins standard_conforming_strings on whatever
// the pool or the role defaults to.
func TestTheMigrationConnectionPinsStandardConformingStrings(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	settings := pool.Config()
	settings.ConnConfig.RuntimeParams["standard_conforming_strings"] = "off"
	off, err := pgxpool.NewWithConfig(ctx, settings)
	require.NoError(t, err)
	t.Cleanup(off.Close)
	var setting string
	require.NoError(t, off.QueryRow(ctx, `SHOW standard_conforming_strings`).Scan(&setting))
	require.Equal(t, "off", setting, "the pool really runs with it off")
	driver, stop, err := migrations.Driver(ctx, off, 20*time.Second)
	require.NoError(t, err)
	defer func() {
		stop()
		require.NoError(t, driver.Close())
	}()
	require.NoError(t, driver.Run(strings.NewReader(`DO $$ BEGIN IF current_setting('standard_conforming_strings')<>'on' THEN RAISE EXCEPTION 'not pinned'; END IF; END $$;`)))
}

// PostgreSQL itself judges a body that ends, rolls back, prepares or leaves open its own transaction (the seal and the
// session check, no parser of ours): each fails with one clear error naming the version, leaves no schema object, and the
// corrected rerun needs no repair.
func TestTransactionControlInABodyFailsClearlyAndLeavesNothing(t *testing.T) {
	for name, body := range map[string]string{
		"commit":                      "CREATE TABLE one(); COMMIT; CREATE TABLE two(); SELECT 1/0;",
		"end":                         "CREATE TABLE one(); END; CREATE TABLE two(); SELECT 1/0;",
		"commit after a CR line end":  "CREATE TABLE one(); -- x\rCOMMIT; CREATE TABLE two(); SELECT 1/0;",
		"commit after a $ identifier": "CREATE TABLE one(); SELECT 1 AS a$$; COMMIT; CREATE TABLE two(); SELECT 1/0; --$$",
		"rollback":                    "CREATE TABLE one(); ROLLBACK; CREATE TABLE two();",
		"prepare transaction":         "CREATE TABLE one(); PREPARE TRANSACTION 'g'; CREATE TABLE two(); SELECT 1/0;",
		"a block of its own opened after rolling back": "CREATE TABLE one(); ROLLBACK; BEGIN; CREATE TABLE two();",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			pool := testkit.EmptyDatabase(t)
			err := migrations.UpFrom(ctx, pool, fixture(body, "CREATE TABLE three();"))
			require.ErrorContains(t, err, "migration 1 body contains transaction control")
			require.Equal(t, []string{"schema_migrations"}, tables(ctx, t, pool), "nothing the body wrote persisted")
			require.Equal(t, "", bookkeeping(ctx, t, pool))
			require.NoError(t, migrations.UpFrom(ctx, pool, fixture("CREATE TABLE one();", "CREATE TABLE three();")), "the corrected rerun needs no repair")
		})
	}
}

// A savepoint after a body rollback is typed 25P01 and names the version as transaction control.
func TestASavepointAfterTheBodyEndedItsOwnBlockFailsAndLeavesNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	err := migrations.UpFrom(ctx, pool, fixture("CREATE TABLE one(); ROLLBACK; SAVEPOINT s; CREATE TABLE two();", "CREATE TABLE three();"))
	require.ErrorContains(t, err, "migration 1 body contains transaction control")
	require.Equal(t, []string{"schema_migrations"}, tables(ctx, t, pool))
	require.Equal(t, "", bookkeeping(ctx, t, pool))
	require.NoError(t, migrations.UpFrom(ctx, pool, fixture("CREATE TABLE one();", "CREATE TABLE three();")), "the corrected rerun needs no repair")
}

// A later version names itself, and the versions before it stay committed and clean.
func TestTransactionControlInALaterVersionNamesItAndKeepsTheEarlierOnes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	err := migrations.UpFrom(ctx, pool, fixture("CREATE TABLE one();", "CREATE TABLE two(); COMMIT; CREATE TABLE three();"))
	require.ErrorContains(t, err, "migration 2 body contains transaction control")
	require.Equal(t, []string{"one", "schema_migrations"}, tables(ctx, t, pool))
	require.Equal(t, "1/clean", bookkeeping(ctx, t, pool))
}

// A string that only hides a COMMIT under standard_conforming_strings=off is lexed under the pinned on: the body fails as
// the syntax error it is, and nothing persists.
func TestAStringHidingACommitOnlyWhenStandardConformingStringsIsOffLeavesNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	body := "CREATE TABLE one(); SELECT 'a\\''; COMMIT; CREATE TABLE two(); SELECT '\\'';"
	require.Error(t, migrations.UpFrom(ctx, pool, fixture(body, "CREATE TABLE three();")))
	require.Equal(t, []string{"schema_migrations"}, tables(ctx, t, pool))
	require.Equal(t, "", bookkeeping(ctx, t, pool))
}

// The old scan refused this valid migration: a /* inside a line comment is just text.
func TestAValidBodyWithABlockCommentOpenerInALineCommentIsAccepted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	require.NoError(t, migrations.UpFrom(ctx, pool, fixture("-- see /* the model */\nCREATE TABLE one();", "CREATE TABLE two();")))
	require.Equal(t, []string{"one", "schema_migrations", "two"}, tables(ctx, t, pool))
}

// SAVEPOINT, ROLLBACK TO and RELEASE stay inside the version's one transaction: they cannot break its atomicity, so a body
// that uses them runs and its stamp commits.
func TestASavepointBodyRunsAndCommitsWithItsStamp(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	body := "CREATE TABLE one(); SAVEPOINT s; CREATE TABLE two(); ROLLBACK TO s; RELEASE SAVEPOINT s; CREATE TABLE three();"
	require.NoError(t, migrations.UpFrom(ctx, pool, fixture(body, "CREATE TABLE four();")))
	require.Equal(t, []string{"four", "one", "schema_migrations", "three"}, tables(ctx, t, pool), "the rolled-back part is gone, the rest committed")
	require.Equal(t, "2/clean", bookkeeping(ctx, t, pool))
}

// The version already runs in one explicit transaction, so a BEGIN of the body's own is a harmless repeat (PostgreSQL warns
// and carries on): atomicity is the same and the stamp commits with the body.
func TestARedundantBeginInTheBodyIsHarmless(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	require.NoError(t, migrations.UpFrom(ctx, pool, fixture("BEGIN; CREATE TABLE one();", "CREATE TABLE two();")))
	require.Equal(t, []string{"one", "schema_migrations", "two"}, tables(ctx, t, pool))
	require.Equal(t, "2/clean", bookkeeping(ctx, t, pool))
}

// Only the seal's own failures are called transaction control: a foreign key violation of the body's own is its own error.
func TestAForeignKeyViolationOfTheBodysOwnIsNotMistakenForTransactionControl(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	body := "CREATE TABLE parent(id int PRIMARY KEY); CREATE TABLE child(parent int REFERENCES parent); INSERT INTO child VALUES (1);"
	err := migrations.UpFrom(ctx, pool, fixture(body, "CREATE TABLE two();"))
	require.ErrorContains(t, err, "violates foreign key constraint")
	require.NotContains(t, err.Error(), "transaction control")
	require.Equal(t, "", bookkeeping(ctx, t, pool))
}

// An ordinary failure is the body's own and is reported as such, whatever the session was left in: an explicit block of
// its own that then fails is rolled back and leaves clean bookkeeping.
func TestAFailureAfterTheBodysOwnBeginIsReportedAsItsOwn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	err := migrations.UpFrom(ctx, pool, fixture("BEGIN; CREATE TABLE one(); SELECT 1/0;", "CREATE TABLE two();"))
	require.ErrorContains(t, err, "division by zero")
	require.NotContains(t, err.Error(), "transaction control")
	require.Equal(t, []string{"schema_migrations"}, tables(ctx, t, pool))
	require.Equal(t, "", bookkeeping(ctx, t, pool))
	require.NoError(t, migrations.UpFrom(ctx, pool, fixture("CREATE TABLE one();", "CREATE TABLE two();")))
}

// Whatever reaches the driver, a body that returns with its block still open is never taken as done: the session is rolled
// back and the run fails.
func TestTheDriverRefusesABodyThatReturnsWithItsTransactionOpen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := testkit.EmptyDatabase(t)
	driver, stop, err := migrations.Driver(ctx, pool, 20*time.Second)
	require.NoError(t, err)
	defer func() {
		stop()
		require.NoError(t, driver.Close())
	}()
	require.ErrorContains(t, driver.Run(strings.NewReader("BEGIN; CREATE TABLE left_open();")), "left its transaction open")
	require.NotContains(t, tables(ctx, t, pool), "left_open")
	require.NoError(t, driver.Run(strings.NewReader("SELECT 1;")), "the session was rolled back and is usable")
}

// The label is decided on the typed PostgreSQL error, never its text: a failure of the body's own is never called transaction
// control, even when its message or the echoed query mentions the seal or PREPARE.
func TestOrdinaryFailuresAreNeverCalledTransactionControl(t *testing.T) {
	for name, c := range map[string]struct{ body, real string }{
		"division by zero":        {"CREATE TABLE one(); SELECT 1/0;", "division by zero"},
		"syntax error":            {"CREATE TABLE one(); SELEC 1;", "syntax error"},
		"a foreign key violation": {"CREATE TABLE p(id int PRIMARY KEY); CREATE TABLE c(p int REFERENCES p); INSERT INTO c VALUES (1);", "violates foreign key constraint"},
		"a missing relation":      {"CREATE TABLE one(); SELECT * FROM missing_table;", "relation \"missing_table\" does not exist"},
		"an application SQLSTATE": {"CREATE TABLE one(); DO $g$ BEGIN RAISE EXCEPTION 'x' USING ERRCODE='AKM01'; END $g$;", "x"},
		"a message that names the seal and PREPARE": {
			"DO $$ BEGIN RAISE EXCEPTION 'PREPARE migration_seal_k_fkey pg_temp.migration_seal does not exist'; END $$;",
			"PREPARE migration_seal_k_fkey",
		},
		"a comment that quotes the seal constraint": {
			"-- constraint \"migration_seal_k_fkey\" relation \"pg_temp.migration_seal\" does not exist\nCREATE TABLE one(); SELECT 1/0;",
			"division by zero",
		},
		"a comment that quotes the missing seal": {
			"-- relation \"pg_temp.migration_seal\" does not exist\nCREATE TABLE one(); SELECT 1/0;",
			"division by zero",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			pool := testkit.EmptyDatabase(t)
			err := migrations.UpFrom(ctx, pool, fixture(c.body, "CREATE TABLE two();"))
			require.ErrorContains(t, err, c.real)
			require.NotContains(t, err.Error(), "transaction control")
			require.Equal(t, []string{"schema_migrations"}, tables(ctx, t, pool))
			require.Equal(t, "", bookkeeping(ctx, t, pool))
		})
	}
}
