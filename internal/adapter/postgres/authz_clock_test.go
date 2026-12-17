package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// A read decides at statement start, an intent at its
// transaction start. Reads run in READ ONLY transactions and intents in READ WRITE ones (scope/scopes.go Read and
// runWrite), so a credential that expires after the transaction began but before the statement denies the read and still
// admits the intent, for the native verdict and for act-as admission (actor_acts_for reads the credential projection
// before the native check; the owner of an organization acts for it). The expiry is committed by another session
// between the two clocks.
func TestGraphEvaluatorClockFollowsTheTransactionMode(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	w := newHolderWitness(t, ctx)
	const update = `SELECT bool_or(allowed) FROM public.authz_native_check(public.authz_subject_row($1),
 ARRAY[ROW($2::uuid,'UPDATE')::public.authz_demand],false)`
	const actsFor = `SELECT public.actor_acts_for($1,$2)`
	var held, acting bool
	require.NoError(t, w.pool.QueryRow(ctx, update, w.owner, w.target).Scan(&held))
	require.NoError(t, w.pool.QueryRow(ctx, actsFor, w.owner, w.target).Scan(&acting))
	require.True(t, held, "the owner credential grants UPDATE before any expiry")
	require.True(t, acting, "the owner acts for the organization before any expiry")
	for _, c := range []struct {
		mode    pgx.TxAccessMode
		allowed bool
	}{{pgx.ReadOnly, false}, {pgx.ReadWrite, true}} {
		_, err := w.pool.Exec(ctx, `UPDATE credential SET expires_at=NULL WHERE actor_id=$1 AND resource_id=$2`, w.owner, w.target)
		require.NoError(t, err)
		tx, err := w.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: c.mode})
		require.NoError(t, err)
		var started time.Time
		require.NoError(t, tx.QueryRow(ctx, `SELECT transaction_timestamp()`).Scan(&started))
		_, err = w.pool.Exec(ctx, `UPDATE credential SET expires_at=$3 WHERE actor_id=$1 AND resource_id=$2`,
			w.owner, w.target, started.Add(200*time.Millisecond))
		require.NoError(t, err)
		time.Sleep(400 * time.Millisecond)
		var allowed, admitted bool
		require.NoError(t, tx.QueryRow(ctx, update, w.owner, w.target).Scan(&allowed))
		require.NoError(t, tx.QueryRow(ctx, actsFor, w.owner, w.target).Scan(&admitted))
		require.NoError(t, tx.Rollback(ctx))
		require.Equal(t, c.allowed, allowed, c.mode)
		require.Equal(t, c.allowed, admitted, "act-as admission, %s", c.mode)
	}
	// both clocks after the expiry: denied in either mode
	require.NoError(t, w.pool.QueryRow(ctx, update, w.owner, w.target).Scan(&held))
	require.NoError(t, w.pool.QueryRow(ctx, actsFor, w.owner, w.target).Scan(&acting))
	require.False(t, held)
	require.False(t, acting)
}
