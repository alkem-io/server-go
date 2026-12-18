package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestReadTransactionBindsBothActorsAndDoesNotLeakContext(t *testing.T) {
	t.Parallel()
	base := testkit.RegistryDatabase(t)
	cfg := base.Config().Copy()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	requester, effective := uuid.New(), uuid.New()
	ctx := app.WithActor(context.Background(), app.ActorContext{Requester: requester, Effective: effective})
	check := func(ctx context.Context, scoped *BoundStore, expectedRequester, expectedEffective uuid.UUID) {
		var actualRequester, actualEffective uuid.UUID
		var isolation, readOnly string
		require.NoError(t, scoped.db.QueryRow(ctx, `SELECT current_setting('app.requester')::uuid,current_setting('app.actor')::uuid,current_setting('transaction_isolation'),current_setting('transaction_read_only')`).Scan(&actualRequester, &actualEffective, &isolation, &readOnly))
		require.Equal(t, expectedRequester, actualRequester)
		require.Equal(t, expectedEffective, actualEffective)
		require.Equal(t, "read committed", isolation)
		require.Equal(t, "on", readOnly)
	}
	refused := errors.New("refused read")
	err = store.WithReadTransaction(ctx, func(ctx context.Context, scoped *BoundStore) error {
		check(ctx, scoped, requester, effective)
		return scoped.WithReadTransaction(ctx, func(ctx context.Context, reused *BoundStore) error {
			require.Same(t, scoped.db, reused.db, "composed reads use the same transaction")
			check(ctx, reused, requester, effective)
			return refused
		})
	})
	require.ErrorIs(t, err, refused)
	var leaked bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT nullif(current_setting('app.actor',true),'') IS NOT NULL OR nullif(current_setting('app.requester',true),'') IS NOT NULL`).Scan(&leaked))
	require.False(t, leaked, "the same pooled connection has no request identity after rollback")
	require.NoError(t, store.WithReadTransaction(app.WithActor(context.Background(), app.ActorContext{Anonymous: true}), func(ctx context.Context, scoped *BoundStore) error {
		check(ctx, scoped, entity.AnonymousActorID, entity.AnonymousActorID)
		return nil
	}))
	missing := app.WithActor(context.Background(), app.ActorContext{Effective: effective})
	require.ErrorIs(t, store.WithReadTransaction(missing, func(context.Context, *BoundStore) error { t.Fatal("missing requester admitted"); return nil }), app.ErrActorUnbound)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, store.WithReadTransaction(canceled, func(context.Context, *BoundStore) error { t.Fatal("canceled read admitted"); return nil }), context.Canceled)
}

func TestRootReadScopeReusesOnePairAndTransactionAcrossRepositories(t *testing.T) {
	t.Parallel()
	base := testkit.RegistryDatabase(t)
	cfg := base.Config().Copy()
	cfg.ConnConfig.Tracer = SQLTracer{}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store, otherRepository := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	for _, expected := range []int{4, 3} {
		stats := &app.SQLStats{}
		ctx := app.WithSQLStats(app.WithActor(context.Background(), app.ActorContext{Requester: entity.AnonymousActorID, Effective: entity.AnonymousActorID, Anonymous: true}), stats)
		var first, second uint32
		require.NoError(t, store.WithReadScope(ctx, func(scopedContext context.Context) error {
			if err := store.WithReadTransaction(scopedContext, func(ctx context.Context, scoped *BoundStore) error {
				return scoped.db.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&first)
			}); err != nil {
				return err
			}
			return otherRepository.WithReadTransaction(scopedContext, func(ctx context.Context, scoped *BoundStore) error {
				return scoped.db.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&second)
			})
		}))
		require.Equal(t, first, second)
		queries, _ := stats.Snapshot()
		require.Equal(t, expected, queries, "cold scope loads codecs once; every scope binds one pair and runs two domain reads")
		require.Equal(t, 2, stats.Controls(), "one BEGIN and one COMMIT remain visible")
	}
}

func TestReadSnapshotBindsPairBeforeTheFirstStatementAndReusesItsScope(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	ctx := app.WithActor(context.Background(), app.ActorContext{Anonymous: true})
	require.NoError(t, store.WithReadTransactionOptions(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(ctx context.Context, snapshot *BoundStore) error {
		return snapshot.WithReadScope(ctx, func(scopedContext context.Context) error {
			return store.WithReadTransaction(scopedContext, func(ctx context.Context, reused *BoundStore) error {
				require.Same(t, snapshot.db, reused.db, "reuse the exact snapshot transaction")
				var requester, effective uuid.UUID
				var isolation, readOnly string
				require.NoError(t, reused.db.QueryRow(ctx, `SELECT current_setting('app.requester')::uuid,current_setting('app.actor')::uuid,current_setting('transaction_isolation'),current_setting('transaction_read_only')`).Scan(&requester, &effective, &isolation, &readOnly))
				require.Equal(t, entity.AnonymousActorID, requester)
				require.Equal(t, requester, effective)
				require.Equal(t, "repeatable read", isolation)
				require.Equal(t, "on", readOnly)
				return nil
			})
		})
	}))
}

func TestWriteTransactionBindsThePairBeforeDomainQueries(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	actor := createTestUser(t, context.Background(), pool, "write-pair-"+uuid.NewString(), uuid.NewString()+"@example.test")
	ctx := app.WithActor(context.Background(), app.ActorContext{Requester: actor.UserID, Effective: actor.UserID})
	require.NoError(t, store.WithTx(ctx, func(ctx context.Context, port app.Transaction) error {
		tx := port.(*transaction)
		var requester, effective uuid.UUID
		require.NoError(t, tx.db.QueryRow(ctx, `SELECT current_setting('app.requester')::uuid,current_setting('app.actor')::uuid`).Scan(&requester, &effective))
		require.Equal(t, actor.UserID, requester)
		require.Equal(t, requester, effective)
		require.ErrorIs(t, pgscope.SetActorContext(ctx, tx.db, app.ActingIdentity{Requester: uuid.New(), Effective: actor.UserID}), domain.ErrForbidden)
		return nil
	}))
}

func TestReadTransactionKeepsTheIntentDeadlineThroughComposedReads(t *testing.T) {
	// Serial: it asserts on elapsed wall time.
	pool := boundedPool(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	ctx := app.WithActor(context.Background(), app.ActorContext{Anonymous: true})
	started := time.Now()
	err := store.WithReadTransaction(ctx, func(_ context.Context, scoped *BoundStore) error {
		_, err := scoped.db.Exec(app.WithActor(context.Background(), app.ActorFrom(ctx)), `SELECT pg_sleep(5)`)
		return err
	})
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.Less(t, time.Since(started), 3*time.Second)
	require.NoError(t, pool.Ping(ctx))
}

func TestMissingSQLViewerContextRemainsAnInternalProgrammingError(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	var actor uuid.UUID
	err := pool.QueryRow(context.Background(), `SELECT bound_actor()`).Scan(&actor)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "AKZ01", pgErr.Code)
	mapped := mapErr(err)
	require.NotErrorIs(t, mapped, domain.ErrForbidden)
	require.NotErrorIs(t, mapped, domain.ErrInvalid)
	require.ErrorAs(t, mapped, &pgErr)
	require.Equal(t, "AKZ01", pgErr.Code)
}

func TestPublicReadCallbackRefusesNestedPoolAcquisition(t *testing.T) {
	t.Parallel()
	base := testkit.RegistryDatabase(t)
	cfg := base.Config().Copy()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	ctx := app.WithActor(context.Background(), app.ActorContext{Anonymous: true})
	acquire := func(ctx context.Context) error {
		return store.WithReadTransaction(ctx, func(context.Context, *BoundStore) error {
			t.Fatal("context-parameter thunk acquired a nested pool transaction")
			return nil
		})
	}
	require.NoError(t, store.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
		require.ErrorIs(t, acquire(ctx), pgscope.ErrNestedAcquisition)
		nested, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		require.ErrorIs(t, store.WithReadTransaction(nested, func(context.Context, *BoundStore) error { t.Fatal("nested pool transaction acquired"); return nil }), pgscope.ErrNestedAcquisition)
		return bound.WithReadTransaction(ctx, func(ctx context.Context, reused *BoundStore) error {
			require.Same(t, bound.db, reused.db)
			var one int
			require.NoError(t, reused.db.QueryRow(ctx, "SELECT 1").Scan(&one))
			require.Equal(t, 1, one)
			return nil
		})
	}))
	require.NoError(t, store.WithTx(provisioningFixtureContext(t, store), func(ctx context.Context, tx app.Transaction) error {
		require.ErrorIs(t, store.WithReadTransaction(ctx, func(context.Context, *BoundStore) error { t.Fatal("nested write callback acquired pool"); return nil }), pgscope.ErrNestedAcquisition)
		return tx.Exec(ctx, "SELECT 1")
	}))
}
