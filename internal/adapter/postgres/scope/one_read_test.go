package scope

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The one-trip read runs its statement read-only (the evaluator then takes statement start, Q14) as the bound identity,
// admits no write, leaves nothing on the connection after its Sync, serves single-row reads only and refuses nesting.
func TestOneReadIsReadOnlyBoundAndAlone(t *testing.T) {
	base := t.Context()
	config := testkit.Database(t).Config().Copy()
	config.MaxConns = 1
	config.ConnConfig.RuntimeParams["transaction_timeout"] = "5000"
	pool, err := pgxpool.NewWithConfig(base, config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	source := New(pool)
	read := oneRead{poolQueries{source.pool}, source.bound}
	requester, effective := uuid.New(), uuid.New()
	ctx := app.WithActor(base, app.ActorContext{Requester: requester, Effective: effective})

	var readOnly, boundRequester, boundEffective string
	require.NoError(t, read.QueryRow(ctx, `SELECT current_setting('transaction_read_only'),current_setting('app.requester'),current_setting('app.actor')`).
		Scan(&readOnly, &boundRequester, &boundEffective))
	require.Equal(t, []string{"on", requester.String(), effective.String()}, []string{readOnly, boundRequester, boundEffective})
	var pgErr *pgconn.PgError
	require.ErrorAs(t, read.QueryRow(ctx, `INSERT INTO entity_reference SELECT NULL,NULL,NULL RETURNING 1`).Scan(new(int)), &pgErr)
	require.Equal(t, "25006", pgErr.Code, "no write in the one-trip read")
	var after string
	require.NoError(t, pool.QueryRow(base, `SELECT current_setting('transaction_read_only')||coalesce(nullif(current_setting('app.actor',true),''),'-')`).Scan(&after))
	require.Equal(t, "off-", after, "flag and bind end with the batch's implicit transaction")

	_, err = read.Exec(ctx, `SELECT 1`)
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = read.Query(ctx, `SELECT 1`)
	require.ErrorIs(t, err, domain.ErrInvalid)
	require.ErrorIs(t, read.QueryRow(context.WithValue(ctx, transactionContextKey{}, true), `SELECT 1`).Scan(new(int)), ErrNestedAcquisition)
	require.ErrorIs(t, read.QueryRow(app.WithActor(base, app.ActorContext{Effective: effective}), `SELECT 1`).Scan(new(int)), app.ErrActorUnbound)
}
