package scope_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestHeldTransactionRefusesEveryNestedAcquisition(t *testing.T) {
	base := testkit.RegistryDatabase(t)
	cfg := base.Config().Copy()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	source := scope.New(pool)
	identity := scope.NewIdentityQueries(source)
	core, logs := observer.New(zap.ErrorLevel)
	ctx := app.WithRequestLogger(app.WithActor(context.Background(), app.ActorContext{Anonymous: true}), zap.New(core).With(zap.String("requestID", "nested-witness")))
	require.NoError(t, source.Read(ctx, time.Second, pgx.TxOptions{}, func(ctx context.Context, tx *scope.View) error {
		checks := map[string]func() error{
			"read": func() error {
				return source.Read(ctx, time.Second, pgx.TxOptions{}, func(context.Context, *scope.View) error { t.Fatal("nested read acquired"); return nil })
			},
			"write": func() error {
				return source.Write(ctx, time.Second, func(context.Context, *scope.View) error { t.Fatal("nested write acquired"); return nil })
			},
			"session": func() error {
				return source.WithSession(ctx, 0, func(context.Context, *scope.Session) error { t.Fatal("nested session acquired"); return nil })
			},
			"unbound list":     func() error { _, err := source.Unbound().FileStorageTargets(ctx); return err },
			"unbound exec":     func() error { return source.Unbound().SweepNotificationPartitions(ctx) },
			"unbound pool":     func() error { _, err := source.Unbound().LoadPublicConfig(ctx); return err },
			"identity email":   func() error { _, err := identity.LookupUserByEmail(ctx, "unused@example.test"); return err },
			"identity subject": func() error { _, err := identity.LookupUserByKratosID(ctx, app.ActorFrom(ctx).Effective); return err },
			"metadata": func() error {
				_, err := source.Unbound().DownloadFile(ctx, sqlc.DownloadFileParams{})
				return err
			},
			"listen": func() error {
				return source.Listen(ctx, scope.NativeStreamChannel, func(string) { t.Fatal("nested listen woke") })
			},
		}
		for name, check := range checks {
			t.Run(name, func(t *testing.T) { require.ErrorIs(t, check(), scope.ErrNestedAcquisition) })
		}
		var one int
		require.NoError(t, tx.QueryRow(ctx, "SELECT 1").Scan(&one))
		require.Equal(t, 1, one)
		return nil
	}))
	require.Len(t, logs.FilterMessage("nested PostgreSQL acquisition").All(), 10)
	for _, entry := range logs.All() {
		require.Equal(t, "nested-witness", entry.ContextMap()["requestID"])
	}
	rows, err := source.Unbound().DownloadFile(ctx, sqlc.DownloadFileParams{})
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestUnboundReadAndWriteEntriesRefuseBeforeOpeningATransaction(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	source := scope.New(pool)
	core, logs := observer.New(zap.ErrorLevel)
	ctx := app.WithRequestLogger(context.Background(), zap.New(core).With(zap.String("requestID", "unbound-entry")))
	require.ErrorIs(t, source.Read(ctx, time.Second, pgx.TxOptions{}, func(context.Context, *scope.View) error { t.Fatal("unbound read callback ran"); return nil }), app.ErrActorUnbound)
	require.ErrorIs(t, source.Write(ctx, time.Second, func(context.Context, *scope.View) error { t.Fatal("unbound write callback ran"); return nil }), app.ErrActorUnbound)
	require.NoError(t, source.WithSession(ctx, 0, func(ctx context.Context, session *scope.Session) error {
		require.ErrorIs(t, session.Write(ctx, time.Second, func(context.Context, *scope.View) error {
			t.Fatal("unbound session write callback ran")
			return nil
		}), app.ErrActorUnbound)
		return nil
	}))
	require.EqualValues(t, 0, pool.Stat().AcquiredConns())
	entries := logs.FilterMessage("unbound actor context").All()
	require.Len(t, entries, 3)
	for _, entry := range entries {
		require.Equal(t, "unbound-entry", entry.ContextMap()["requestID"])
	}
}

func TestUnmintedViewCannotQueryOrDeriveAuthority(t *testing.T) {
	var view scope.View
	ctx := app.WithActor(t.Context(), app.ActorContext{Anonymous: true})
	_, err := view.Exec(ctx, "SELECT 1")
	require.ErrorIs(t, err, app.ErrActorUnbound)
	_, err = view.Query(ctx, "SELECT 1")
	require.ErrorIs(t, err, app.ErrActorUnbound)
	require.ErrorIs(t, view.QueryRow(ctx, "SELECT 1").Scan(), app.ErrActorUnbound)
	for _, use := range []func(context.Context, func(context.Context, *scope.View) error) error{view.Use, view.WithSavepoint} {
		require.ErrorIs(t, use(ctx, func(context.Context, *scope.View) error { t.Fatal("unminted capability ran"); return nil }), app.ErrActorUnbound)
	}
}

func TestSavepointCarriesPreviewCallbacksOnlyIntoTheCommittedOwner(t *testing.T) {
	source := scope.New(testkit.RegistryDatabase(t))
	ctx := app.WithActor(t.Context(), app.ActorContext{Anonymous: true})
	rolledBack := errors.New("discard the child")
	var scheduled []string
	require.NoError(t, source.Read(ctx, time.Second, pgx.TxOptions{}, func(ctx context.Context, view *scope.View) error {
		require.ErrorIs(t, view.WithSavepoint(ctx, func(_ context.Context, nested *scope.View) error {
			nested.AfterCommit(func(context.Context) { scheduled = append(scheduled, "rolled back") })
			return rolledBack
		}), rolledBack)
		require.NoError(t, view.WithSavepoint(ctx, func(_ context.Context, nested *scope.View) error {
			nested.AfterCommit(func(context.Context) { scheduled = append(scheduled, "committed") })
			return nil
		}))
		require.Empty(t, scheduled, "releasing a savepoint does not commit the owner")
		return nil
	}))
	require.Equal(t, []string{"committed"}, scheduled)
}
