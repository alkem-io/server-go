package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestC3Step4ReadOnlyEntriesRefuseWriteOptionsBeforeAcquisition(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := NewStore(source, deploymentconfig.DefaultCorePolicy())
	before := pool.Stat().AcquireCount()
	options := pgx.TxOptions{AccessMode: pgx.ReadWrite}
	require.ErrorIs(t, store.WithReadTransactionOptions(t.Context(), options, func(context.Context, *BoundStore) error {
		t.Fatal("read-write options reached the store callback")
		return nil
	}), domain.ErrInvalid)
	require.ErrorIs(t, source.Read(t.Context(), source.TransactionBound(), options, func(context.Context, *pgscope.View) error {
		t.Fatal("read-write options reached the source callback")
		return nil
	}), domain.ErrInvalid)
	require.Equal(t, before, pool.Stat().AcquireCount())
	require.Zero(t, pool.Stat().AcquiredConns())
}

func TestC3Step4HeldReadRefusesForeignPoolAndChangedPair(t *testing.T) {
	t.Parallel()
	base := testkit.RegistryDatabase(t)
	configuration := base.Config().Copy()
	configuration.ConnConfig.Tracer = SQLTracer{}
	pool, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	foreign, err := pgxpool.NewWithConfig(t.Context(), configuration.Copy())
	require.NoError(t, err)
	t.Cleanup(foreign.Close)
	actor := createTestUser(t, t.Context(), base, "c3-read-"+uuid.NewString(), uuid.NewString()+"@example.test")
	other := createTestUser(t, t.Context(), base, "c3-other-"+uuid.NewString(), uuid.NewString()+"@example.test")
	stats := &app.SQLStats{}
	ctx := app.WithSQLStats(app.WithActor(t.Context(), app.ActorContext{Requester: actor.UserID, Effective: actor.UserID}), stats)
	store, foreignStore := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), NewStore(pgscope.New(foreign), deploymentconfig.DefaultCorePolicy())
	require.NoError(t, store.WithReadScope(ctx, func(ctx context.Context) error {
		queries, _ := stats.Snapshot()
		acquisitions := foreign.Stat().AcquireCount()
		require.ErrorIs(t, foreignStore.WithReadTransaction(ctx, func(context.Context, *BoundStore) error {
			t.Fatal("foreign pool reused another source's scope")
			return nil
		}), domain.ErrInvalid)
		require.Equal(t, acquisitions, foreign.Stat().AcquireCount())
		return store.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
			changed := app.WithActor(ctx, app.ActorContext{Requester: other.UserID, Effective: other.UserID})
			require.ErrorIs(t, bound.WithReadTransaction(changed, func(context.Context, *BoundStore) error {
				t.Fatal("held transaction accepted a different actor pair")
				return nil
			}), app.ErrActorUnbound)
			after, _ := stats.Snapshot()
			require.Equal(t, queries, after, "both refusals precede SQL")
			var requester, effective uuid.UUID
			require.NoError(t, bound.db.QueryRow(ctx, `SELECT current_setting('app.requester')::uuid,current_setting('app.actor')::uuid`).Scan(&requester, &effective))
			require.Equal(t, actor.UserID, requester)
			require.Equal(t, actor.UserID, effective)
			return nil
		})
	}))
	require.Zero(t, foreign.Stat().AcquiredConns())
}

func TestC3Step4BoundEntriesCannotReplaceAnExistingSQLPair(t *testing.T) {
	t.Parallel()
	base := testkit.RegistryDatabase(t)
	configuration := base.Config().Copy()
	configuration.ConnConfig.Tracer = SQLTracer{}
	pool, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	actor := createTestUser(t, t.Context(), pool, "c3-bound-"+uuid.NewString(), uuid.NewString()+"@example.test")
	other := createTestUser(t, t.Context(), pool, "c3-replace-"+uuid.NewString(), uuid.NewString()+"@example.test")
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor.UserID, Effective: actor.UserID})
	source := pgscope.New(pool)
	require.NoError(t, source.Write(ctx, source.TransactionBound(), func(ctx context.Context, view *pgscope.View) error {
		bound := NewStore(source, deploymentconfig.DefaultCorePolicy()).BindView(view)
		stats := &app.SQLStats{}
		changed := app.WithSQLStats(app.WithActor(ctx, app.ActorContext{Requester: other.UserID, Effective: other.UserID}), stats)
		require.ErrorIs(t, bound.WithReadTransaction(changed, func(context.Context, *BoundStore) error {
			t.Fatal("read callback ran after the View refused a different identity")
			return nil
		}), app.ErrActorUnbound)
		require.ErrorIs(t, bound.WithTx(changed, func(context.Context, app.Transaction) error {
			t.Fatal("write callback ran after the View refused a different identity")
			return nil
		}), app.ErrActorUnbound)
		queries, _ := stats.Snapshot()
		require.Zero(t, queries, "each refusal precedes SQL at the checked View boundary")
		require.Zero(t, stats.Controls(), "bound operations must not acquire another transaction")
		var requester, effective uuid.UUID
		require.NoError(t, view.QueryRow(ctx, `SELECT current_setting('app.requester')::uuid,current_setting('app.actor')::uuid`).Scan(&requester, &effective))
		require.Equal(t, actor.UserID, requester)
		require.Equal(t, actor.UserID, effective)
		return nil
	}))
}
