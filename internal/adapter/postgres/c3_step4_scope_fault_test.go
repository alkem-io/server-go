package postgres

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

type c3Step4CancelQuery struct {
	SQLTracer
	needle string
	cancel context.CancelFunc
	fired  atomic.Bool
}

func (tr *c3Step4CancelQuery) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = tr.SQLTracer.TraceQueryStart(ctx, conn, data)
	if strings.Contains(data.SQL, tr.needle) && tr.fired.CompareAndSwap(false, true) {
		tr.cancel()
	}
	return ctx
}

func TestC3Step4ReadCancellationWhileBindingSkipsCallback(t *testing.T) {
	t.Parallel()
	base := testkit.RegistryDatabase(t)
	actor := createTestUser(t, t.Context(), base, "c3-cancel-"+uuid.NewString(), uuid.NewString()+"@example.test")
	ctx, cancel := context.WithCancel(app.WithActor(t.Context(), app.ActorContext{Requester: actor.UserID, Effective: actor.UserID}))
	defer cancel()
	tracer := &c3Step4CancelQuery{needle: "set_config('app.actor'", cancel: cancel}
	configuration := base.Config().Copy()
	configuration.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	source := pgscope.New(pool)
	err = source.Read(ctx, source.TransactionBound(), pgx.TxOptions{}, func(context.Context, *pgscope.View) error {
		t.Fatal("canceled identity binding admitted the read callback")
		return nil
	})
	require.True(t, tracer.fired.Load(), "cancellation must occur after BEGIN at the pair statement")
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, pool.Stat().AcquiredConns())
	require.NoError(t, pool.Ping(t.Context()))
}

func TestC3Step4ActorBindingAndSavepointKeepActualTransactionFailures(t *testing.T) {
	t.Parallel()
	base := testkit.RegistryDatabase(t)
	configuration := base.Config().Copy()
	configuration.ConnConfig.Tracer = SQLTracer{}
	pool, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	actor := createTestUser(t, t.Context(), pool, "c3-fault-"+uuid.NewString(), uuid.NewString()+"@example.test")
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor.UserID, Effective: actor.UserID})
	source := pgscope.New(pool)
	stats := &app.SQLStats{}
	unbound := app.WithSQLStats(t.Context(), stats)
	before := pool.Stat().AcquireCount()
	require.ErrorIs(t, source.Write(unbound, source.TransactionBound(), func(context.Context, *pgscope.View) error {
		t.Fatal("unbound identity reached the write callback")
		return nil
	}), app.ErrActorUnbound)
	queries, _ := stats.Snapshot()
	require.Zero(t, queries)
	require.Equal(t, before, pool.Stat().AcquireCount())
	err = source.Write(ctx, source.TransactionBound(), func(ctx context.Context, view *pgscope.View) error {
		_, err := view.Exec(ctx, `SELECT 1/0`)
		var cause *pgconn.PgError
		require.ErrorAs(t, err, &cause)
		require.Equal(t, "22012", cause.Code)
		err = view.WithSavepoint(ctx, func(context.Context, *pgscope.View) error {
			t.Fatal("aborted transaction reached a savepoint callback")
			return nil
		})
		require.ErrorAs(t, err, &cause)
		require.Equal(t, "25P02", cause.Code, "savepoint must preserve the aborted-transaction error")
		bound := NewStore(source, deploymentconfig.DefaultCorePolicy()).BindView(view)
		err = bound.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
			var one int
			err := bound.db.QueryRow(ctx, `SELECT 1`).Scan(&one)
			require.Zero(t, one, "aborted transaction must not return a result")
			return err
		})
		require.ErrorAs(t, err, &cause)
		require.Equal(t, "25P02", cause.Code)
		return errFixtureRollback
	})
	require.ErrorIs(t, err, errFixtureRollback)
	require.Zero(t, pool.Stat().AcquiredConns())
	require.NoError(t, pool.Ping(ctx))
}

func TestC3Step4SessionConnectionFailureNeverRunsCallback(t *testing.T) {
	t.Parallel()
	base := testkit.RegistryDatabase(t)
	configuration := base.Config().Copy()
	configuration.ConnConfig.Database += "_missing"
	pool, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	err = pgscope.New(pool).WithSession(t.Context(), 0, func(context.Context, *pgscope.Session) error {
		t.Fatal("session callback ran without a database connection")
		return nil
	})
	var cause *pgconn.PgError
	require.ErrorAs(t, err, &cause)
	require.Equal(t, "3D000", cause.Code)
	require.Zero(t, pool.Stat().AcquiredConns())
	require.NoError(t, base.Ping(t.Context()))
}
