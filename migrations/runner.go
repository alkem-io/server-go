package migrations

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync/atomic"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	migrationpgx "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/alkem-io/server-go/internal/logging"
)

func Fingerprint() (string, error) {
	fingerprints, err := Fingerprints()
	if err != nil {
		return "", err
	}
	return fingerprints[len(fingerprints)-1], nil
}

// Fingerprints lists the embedded chain prefixes in migration order.
func Fingerprints() ([]string, error) {
	chain, err := stamps(FS)
	if err != nil {
		return nil, err
	}
	fingerprints := make([]string, len(chain))
	for i, stamp := range chain {
		fingerprints[i] = stamp.digest
	}
	return fingerprints, nil
}

type SchemaReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func Check(ctx context.Context, pool SchemaReader) error {
	expected, err := Fingerprint()
	if err != nil {
		return err
	}
	return checkStamp(ctx, pool, expected)
}

func checkStamp(ctx context.Context, pool SchemaReader, expected string) error {
	actual, _, err := liveStamp(ctx, pool)
	if err != nil {
		return err
	}
	if actual != expected {
		return logging.Diagnostic("database initialization fingerprint mismatch").Annotate(
			fmt.Errorf("database initialization fingerprint mismatch: live=%q embedded=%q", actual, expected))
	}
	return nil
}

// liveStamp reads the schema comment and whether the schema holds anything besides golang-migrate's bookkeeping.
func liveStamp(ctx context.Context, pool SchemaReader) (stamp string, populated bool, err error) {
	err = pool.QueryRow(ctx, `SELECT coalesce(obj_description('public'::regnamespace,'pg_namespace'),''),
 EXISTS(SELECT FROM pg_class WHERE relnamespace='public'::regnamespace AND relname NOT IN ('schema_migrations','schema_migrations_pkey')) OR EXISTS(SELECT FROM pg_proc WHERE pronamespace='public'::regnamespace)`).Scan(&stamp, &populated)
	return stamp, populated, err
}

func Up(ctx context.Context, pool *pgxpool.Pool) error { return up(ctx, pool, FS) }

func up(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer func() {
		if err != nil {
			err = errors.Join(ctx.Err(), err)
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return fmt.Errorf("migration initialization requires a bounded context")
	}
	remaining := time.Until(deadline)
	chain, err := stamps(fsys)
	if err != nil {
		return err
	}
	versions := ledger{chain: chain, live: func() (string, bool, error) { return liveStamp(ctx, pool) }}
	actual, populated, err := versions.live()
	if err != nil {
		return err
	}
	if _, known := versions.version(actual, populated); !known {
		return fmt.Errorf("database initialization fingerprint mismatch: live=%q embedded=%q", actual, versions.head())
	}
	runner, closeRunner, err := newRunner(ctx, pool, fsys, versions, remaining)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeRunner()) }()
	if err := versions.apply(runner); err != nil {
		return err
	}
	return checkStamp(ctx, pool, versions.head())
}

func newRunner(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS, versions ledger, remaining time.Duration) (*migrate.Migrate, func() error, error) {
	driver, stop, err := migrationDriver(ctx, pool, remaining)
	if err != nil {
		return nil, nil, err
	}
	files, err := iofs.New(fsys, ".")
	if err != nil {
		stop()
		return nil, nil, errors.Join(err, driver.Close())
	}
	runner, err := migrate.NewWithInstance("embedded", &stampedSource{Driver: files, digests: versions.digests()}, pool.Config().ConnConfig.Database, &provenDriver{Driver: driver, versions: versions})
	if err != nil {
		stop()
		return nil, nil, errors.Join(err, files.Close(), driver.Close())
	}
	runner.LockTimeout = remaining
	return runner, func() error {
		sourceErr, databaseErr := runner.Close()
		stop()
		return errors.Join(sourceErr, databaseErr)
	}, nil
}

func migrationDriver(ctx context.Context, pool *pgxpool.Pool, timeout time.Duration) (database.Driver, func() bool, error) {
	settings := pool.Config().ConnConfig.Copy()
	settings.RuntimeParams["standard_conforming_strings"] = "on" // a body is always parsed under the semantics it was written for
	var backend atomic.Pointer[pgconn.PgConn]
	stop := context.AfterFunc(ctx, func() {
		if connection := backend.Load(); connection != nil {
			_ = connection.Conn().Close()
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
			defer cancel()
			_ = connection.CancelRequest(cleanup)
		}
	})
	db := stdlib.OpenDB(*settings,
		stdlib.OptionBeforeConnect(func(_ context.Context, config *pgx.ConnConfig) error {
			deadline, _ := ctx.Deadline()
			config.ConnectTimeout = time.Until(deadline)
			if config.ConnectTimeout <= 0 {
				return context.DeadlineExceeded
			}
			return ctx.Err()
		}),
		stdlib.OptionAfterConnect(func(_ context.Context, connection *pgx.Conn) error {
			backend.Store(connection.PgConn())
			return ctx.Err()
		}))
	db.SetMaxOpenConns(1)
	closeFailed := func() error {
		stop()
		if connection := backend.Load(); connection != nil {
			_ = connection.Conn().Close()
		}
		return db.Close()
	}
	if err := db.PingContext(ctx); err != nil {
		return nil, nil, errors.Join(err, closeFailed())
	}
	// golang-migrate uses background contexts for metadata queries; its backend must be canceled too.
	driver, err := migrationpgx.WithInstance(db, &migrationpgx.Config{SchemaName: "public", StatementTimeout: timeout})
	if err != nil {
		return nil, nil, errors.Join(err, closeFailed())
	}
	return &sealedDriver{Driver: driver, status: func() byte { return backend.Load().TxStatus() }}, stop, nil
}

var errOpenTransaction = errors.New("the body left its transaction open")

// sealedDriver rolls back an aborted transaction so the session can release the migration lock.
// A body that leaves a transaction open without an error is also refused.
type sealedDriver struct {
	database.Driver
	status func() byte
}

func (d *sealedDriver) Run(body io.Reader) error {
	err := d.Driver.Run(body)
	if d.status() == 'I' {
		return err
	}
	rollback := d.Driver.Run(strings.NewReader("ROLLBACK"))
	if err == nil {
		err = errOpenTransaction
	}
	return errors.Join(err, rollback)
}

type stampedSource struct {
	source.Driver
	digests map[uint]string
}
type stampedReader struct {
	io.Reader
	io.Closer
}

// The seal makes PostgreSQL itself the judge of the one transaction, with no parser of ours beside its own: the body opens
// with a session-local row whose deferred foreign key can never be met, and the stamp deletes it last. A COMMIT, END or
// PREPARE TRANSACTION hidden in the body meets that key first and fails, nothing persisting; a hidden ROLLBACK drops the
// seal, which the seal close reports with its reserved SQLSTATE. ON COMMIT DROP leaves nothing behind; no model table is added.
const (
	sealOpen = "BEGIN; CREATE TEMP TABLE pg_temp.migration_seal_key(k int PRIMARY KEY) ON COMMIT DROP; " +
		"CREATE TEMP TABLE pg_temp.migration_seal(k int REFERENCES pg_temp.migration_seal_key DEFERRABLE INITIALLY DEFERRED) ON COMMIT DROP; " +
		"INSERT INTO pg_temp.migration_seal VALUES (1);\n"
	sealClose = "\n;\nDO $alkemio_migration_seal$ BEGIN IF to_regclass('pg_temp.migration_seal') IS NULL THEN RAISE EXCEPTION 'migration seal lost' USING ERRCODE = 'AKG01'; END IF; DELETE FROM pg_temp.migration_seal; END $alkemio_migration_seal$;\n"
	sealEnd   = "COMMIT;\n"
)

// ReadUp sends one explicit transaction per version: body, stamp and clean version row commit together.
func (s *stampedSource) ReadUp(version uint) (io.ReadCloser, string, error) {
	reader, identifier, err := s.Driver.ReadUp(version)
	if err != nil {
		return reader, identifier, err
	}
	digest, ok := s.digests[version]
	if !ok {
		return nil, "", errors.Join(fmt.Errorf("migration %d has no stamp", version), reader.Close())
	}
	record := fmt.Sprintf("COMMENT ON SCHEMA public IS '%s';\n"+
		"DELETE FROM public.schema_migrations;\nINSERT INTO public.schema_migrations(version, dirty) VALUES (%d, false);\n", digest, version)
	body := io.MultiReader(strings.NewReader(sealOpen), reader, strings.NewReader(sealClose+record+sealEnd))
	return &stampedReader{Reader: body, Closer: reader}, identifier, nil
}
