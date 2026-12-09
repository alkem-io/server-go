package scope

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestQueryOperationReadScope(t *testing.T) {
	ctx := t.Context()
	owner := testkit.RegistryDatabase(t)
	_, err := owner.Exec(ctx, `CREATE TABLE operation_read_probe (value integer); INSERT INTO operation_read_probe VALUES (0)`)
	require.NoError(t, err)
	configuration := owner.Config().Copy()
	configuration.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	source := New(pool)
	identity := app.ActorContext{Requester: uuid.New(), Effective: uuid.New()}
	bound := app.WithActor(ctx, identity)
	read := func(ctx context.Context, value int, isolation string) {
		t.Helper()
		require.NoError(t, source.Read(ctx, time.Second, pgx.TxOptions{}, func(ctx context.Context, view *View) error {
			var got int
			var level string
			var pair, readOnly bool
			if err := view.QueryRow(ctx, `SELECT value,current_setting('transaction_isolation'),
 current_setting('app.actor')=$1::uuid::text AND current_setting('app.requester')=$2::uuid::text,
 current_setting('transaction_read_only')='on' FROM operation_read_probe`, identity.Effective, identity.Requester).Scan(&got, &level, &pair, &readOnly); err != nil {
				return err
			}
			require.Equal(t, value, got)
			require.Equal(t, isolation, level)
			require.True(t, pair && readOnly)
			return nil
		}))
	}
	refused := func(context.Context, *View) error { t.Fatal("wrong pair reached a read"); return nil }
	require.NoError(t, source.QueryOperation(bound, time.Second, func(ctx context.Context) error {
		read(ctx, 0, "repeatable read")
		require.ErrorIs(t, source.QueryOperation(ctx, time.Second, func(context.Context) error {
			t.Fatal("a second operation would acquire the only connection")
			return nil
		}), ErrNestedAcquisition)
		_, err := owner.Exec(ctx, `UPDATE operation_read_probe SET value=1`)
		require.NoError(t, err)
		read(ctx, 0, "repeatable read")
		other := app.WithActor(ctx, app.ActorContext{Requester: identity.Requester, Effective: uuid.New()})
		require.ErrorIs(t, source.Read(other, time.Second, pgx.TxOptions{}, refused), app.ErrActorUnbound)
		return nil
	}))
	require.NoError(t, source.QueryOperation(bound, time.Second, func(ctx context.Context) error {
		read(context.WithValue(ctx, app.SingleStatementReadKey{}, true), 1, "read committed")
		return nil
	}))
	var reset bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT nullif(current_setting('app.actor',true),'') IS NULL
 AND nullif(current_setting('app.requester',true),'') IS NULL AND current_setting('transaction_read_only')='off'`).Scan(&reset))
	require.True(t, reset)
	_, err = pool.Exec(ctx, `SELECT set_config('app.actor',$1::uuid::text,false)`, uuid.New())
	require.NoError(t, err)
	require.ErrorIs(t, source.QueryOperation(bound, time.Second, func(ctx context.Context) error {
		return source.Read(ctx, time.Second, pgx.TxOptions{}, func(ctx context.Context, view *View) error {
			return view.QueryRow(ctx, `SELECT current_setting('scope.statement_must_not_run')`).Scan(new(string))
		})
	}), domain.ErrForbidden)
}
