package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

const (
	witnessBound = 400 * time.Millisecond
	// witnessAttempts bounds how often a witness may find the host too slow to finish its setup inside witnessBound.
	witnessAttempts = 5
	// ampleBound is for tests whose claim is not about the bound: the deadline must not be what they measure.
	ampleBound = time.Minute
)

func poolWithBound(t *testing.T, bound time.Duration) *pgxpool.Pool {
	t.Helper()
	private := testkit.RegistryDatabase(t)
	url := private.Config().ConnString()
	poolConfig, err := (config.DB{URL: url, TransactionTimeout: bound}).PoolConfig()
	require.NoError(t, err)
	poolConfig.ConnConfig.Database = private.Config().ConnConfig.Database
	if testkit.TestPoolProbe != nil {
		testkit.TestPoolProbe(t, poolConfig, true)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), poolConfig)
	require.NoError(t, err)
	testkit.RequireSchema(t, context.Background(), pool)
	var database string
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT current_database()`).Scan(&database))
	require.Equal(t, private.Config().ConnConfig.Database, database)
	t.Cleanup(pool.Close)
	return pool
}

// boundedPool is the pool a witness runs on: the short bound it has to hit. The bound starts at the transaction, so a
// witness warms the connection first and retries a setup the host was too slow to finish inside it (see witnessAttempts).
func boundedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := poolWithBound(t, witnessBound)
	require.NoError(t, pool.Ping(context.Background()))
	return pool
}

func entityExists(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) bool {
	t.Helper()
	var exists bool
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT EXISTS(SELECT 1 FROM entity WHERE id=$1)`, id).Scan(&exists))
	return exists
}

// A transaction held past DB_TRANSACTION_TIMEOUT is ended by the server (SQLSTATE 25P04) and surfaces as unavailable;
// nothing it wrote is admitted.
func TestServerEndsATransactionHeldPastTheBound(t *testing.T) {
	pool := boundedPool(t)
	ctx := context.Background()
	var tx pgx.Tx
	var id uuid.UUID
	for attempt := 1; tx == nil; attempt++ {
		require.LessOrEqual(t, attempt, witnessAttempts, "the host could not finish one insert inside %s in %d attempts", witnessBound, witnessAttempts)
		candidate, err := pool.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = candidate.Rollback(context.Background()) })
		id = uuid.New()
		_, err = candidate.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES($1,'licensing',$2,'00000000-0000-0000-0000-00000000000b')`, id, entity.PlatformID)
		if err != nil {
			// the bound ended the transaction during setup, before the statement under test: not what this witness measures
			requireTimeoutEnded(t, err)
			_ = candidate.Rollback(ctx)
			continue
		}
		tx = candidate
	}
	started := time.Now()
	_, err := tx.Exec(ctx, `SELECT pg_sleep(5)`)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "25P04", pgErr.Code)
	require.Less(t, time.Since(started), 3*time.Second, "the server, not the sleep, ended the transaction")
	require.ErrorIs(t, mapErr(err), domain.ErrUnavailable)
	require.False(t, entityExists(t, pool, id), "a terminated transaction admits nothing")
}

// requireTimeoutEnded: the only way setup may fail inside a witness is the bound itself, on the server or in Go.
func requireTimeoutEnded(t *testing.T, err error) {
	t.Helper()
	require.True(t, endedByTimeout(err), "setup failed for a reason other than the bound: %v", err)
}

// The Go deadline ends a statement on its own, whatever ctx the repository passed. The server's timeout is set far beyond
// it here, so only the Go deadline can end the statement and the proof does not race the server (in production both come
// from one value, and either ending the unit of work is unavailable with nothing admitted; the server side has its own
// witness above).
func TestIntentDeadlineBoundsEveryStatementOfATransaction(t *testing.T) {
	pool := poolWithBound(t, ampleBound)
	require.NoError(t, pool.Ping(context.Background()))
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	store.transactionBound = witnessBound
	var id uuid.UUID
	for attempt := 1; id == uuid.Nil; attempt++ {
		require.LessOrEqual(t, attempt, witnessAttempts, "the host could not finish one insert inside %s in %d attempts", witnessBound, witnessAttempts)
		started := time.Now()
		err := store.WithTx(sweeperServiceContext(t, pool), func(ctx context.Context, tx app.Transaction) error {
			if err := tx.(*transaction).db.QueryRow(app.WithActor(context.Background(), app.ActorFrom(ctx)), `INSERT INTO entity(entity_type,parent_id,created_by) VALUES('licensing',platform_id(),'00000000-0000-0000-0000-00000000000b') RETURNING id`).Scan(&id); err != nil {
				return err
			}
			_, err := tx.(*transaction).db.Exec(app.WithActor(context.Background(), app.ActorFrom(ctx)), `SELECT pg_sleep(5)`)
			return err
		})
		// every attempt, whether or not setup fit inside the bound, ends unavailable and promptly
		require.ErrorIs(t, err, domain.ErrUnavailable)
		require.True(t, errors.Is(err, context.DeadlineExceeded), "the Go deadline fired: %v", err)
		require.Less(t, time.Since(started), 3*time.Second)
	}
	require.False(t, entityExists(t, pool, id), "a bounded-out unit of work admits nothing")
}

// A unit of work inside the bound commits normally: the deadline is a ceiling, not a tax.
func TestTransactionInsideTheBoundCommits(t *testing.T) {
	pool := poolWithBound(t, ampleBound)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	var id uuid.UUID
	require.NoError(t, store.WithTx(sweeperServiceContext(t, pool), func(ctx context.Context, tx app.Transaction) error {
		return tx.(*transaction).db.QueryRow(ctx, `INSERT INTO entity(entity_type,parent_id,created_by) VALUES('licensing',platform_id(),'00000000-0000-0000-0000-00000000000b') RETURNING id`).Scan(&id)
	}))
	require.True(t, entityExists(t, pool, id))
}

// Every component that opens transactions on the pool takes the one bound the pool enforces on the server.
func TestEveryTransactionOpenerTakesThePoolBound(t *testing.T) {
	pool := poolWithBound(t, witnessBound)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	require.Equal(t, witnessBound, store.transactionBound)
	require.Equal(t, witnessBound, NewSweeper(store, zap.NewNop()).store.transactionBound)
}

// A failing statement inside a bounded transaction surfaces its own error and releases the deadline; the unit of work
// is rolled back and the pool stays usable.
func TestBoundedTransactionSurfacesStatementErrors(t *testing.T) {
	pool := poolWithBound(t, ampleBound)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	err := store.WithTx(sweeperServiceContext(t, pool), func(ctx context.Context, tx app.Transaction) error {
		_, err := tx.(*transaction).db.Query(app.WithActor(context.Background(), app.ActorFrom(ctx)), `SELECT no_such_column FROM entity`)
		return err
	})
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "42703", pgErr.Code)
	require.NotErrorIs(t, err, domain.ErrUnavailable)
	require.NoError(t, pool.Ping(context.Background()))
}

// Driver errors map to the domain sentinels callers branch on; a timeout of either kind is unavailable.
func TestMapErrTimeoutsAndConstraints(t *testing.T) {
	for code, want := range map[string]error{
		"25P04": domain.ErrUnavailable,
		"23502": domain.ErrInvalid,
		"23514": domain.ErrInvalid,
		"23505": domain.ErrConflict,
		"23503": domain.ErrNotFound,
		"AKN01": domain.ErrNotFound,
	} {
		require.ErrorIs(t, mapErr(&pgconn.PgError{Code: code, Message: "m"}), want, code)
	}
	require.ErrorIs(t, mapErr(context.DeadlineExceeded), domain.ErrUnavailable)
	require.NotErrorIs(t, mapErr(errors.New("other")), domain.ErrUnavailable)
}

func TestIntentDeadlineBoundsNestedSavepoints(t *testing.T) {
	// Keep the server backstop beyond the Go deadline, as in the statement witness above.
	pool := poolWithBound(t, ampleBound)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	store.transactionBound = witnessBound
	started := time.Now()
	err := store.WithTx(sweeperServiceContext(t, pool), func(ctx context.Context, tx app.Transaction) error {
		return tx.(*transaction).db.WithSavepoint(ctx, func(ctx context.Context, nested *pgscope.View) error {
			_, err := nested.Exec(app.WithActor(context.Background(), app.ActorFrom(ctx)), `SELECT pg_sleep(5)`)
			return err
		})
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.Less(t, time.Since(started), 3*time.Second, "the nested statement carries the intent deadline")
}
