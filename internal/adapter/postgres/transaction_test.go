package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func transactionPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := testkit.Database(t)
	require.NoError(t, pool.Ping(context.Background()))
	t.Cleanup(pool.Close)
	return pool
}

func TestTransactionAtomicityAndCommitMapping(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := sweeperServiceContext(t, pool)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	mirror := testkit.DeclareOutbox(t, ctx, pool, "fixture", "immutable_fact", false, "test.atomic.v1")
	registry, err := LoadRegistry(ctx, pgscope.New(pool), mirror, consumers.Core(ctx, t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.NoError(t, err)
	store.SetRegistry(registry)
	id := uuid.New()
	forced := errors.New("forced after enqueue")
	write := func(ctx context.Context, tx app.Transaction) error {
		id = uuid.New()
		if err := tx.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES($1,'licensing',platform_id(),'00000000-0000-0000-0000-00000000000b')`, id); err != nil {
			return err
		}

		return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: "test.atomic.v1", AggregateID: id, Payload: []byte(`{}`)}})
	}
	err = store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		if err := write(ctx, tx); err != nil {
			return err
		}
		return forced
	})
	require.ErrorIs(t, err, forced)
	var n int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM entity WHERE id=$1", id).Scan(&n))
	require.Zero(t, n)
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM outbox WHERE aggregate_id=$1", id).Scan(&n))
	require.Zero(t, n)
	require.NoError(t, store.WithTx(ctx, write))
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='test.atomic.v1'", id).Scan(&n))
	require.Equal(t, 1, n)
	// Missing specialization is rejected by the deferred completeness trigger at COMMIT.
	err = store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		return tx.Exec(ctx, "INSERT INTO entity(id,entity_type,parent_id) VALUES ($1,'user',$2)", uuid.New(), entity.PlatformID)
	})
	require.ErrorIs(t, err, domain.ErrInvalid)
}

func TestTransactionDeadlockRetryExactlyOnce(t *testing.T) {
	// Serial: it writes to the database DATABASE_URL names, which every package shares.
	pool := transactionPool(t)
	ctx := sweeperServiceContext(t, pool)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	calls := 0
	err := store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		calls++
		if calls == 1 {
			return tx.Exec(ctx, `DO $$ BEGIN RAISE EXCEPTION 'deadlock fixture' USING ERRCODE='40P01'; END $$`)
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	calls = 0
	err = store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		calls++
		return tx.Exec(ctx, `DO $$ BEGIN RAISE EXCEPTION 'deadlock fixture' USING ERRCODE='40P01'; END $$`)
	})
	require.Error(t, err)
	require.Equal(t, 2, calls)
}
