package postgres

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

func TestHandleMintRejectsStaleSnapshotIsolation(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	for _, isolation := range []pgx.TxIsoLevel{pgx.RepeatableRead, pgx.Serializable} {
		t.Run(string(isolation), func(t *testing.T) {
			tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: isolation})
			require.NoError(t, err)
			t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
			_, err = tx.Exec(ctx, `SELECT mint_handle('user',platform_id(),'Snapshot')`)
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, "AKN04", pgErr.Code)
		})
	}
}

// Minting reads each window of candidates as one set: the 41st entity of one name gets the first free handle after
// windows of 16 and 32 and asks handle_allowed once, where probing one candidate at a time asked it 41 times (#236).
func TestHandleMintReadsCandidateWindowsAsSets(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(ctx, `SET LOCAL track_functions='all'`)
	require.NoError(t, err)
	for i := range 40 {
		_, err = tx.Exec(ctx, `SELECT create_user_graph(NULL,$1,'Shared','Name','Shared Name')`, fmt.Sprintf("shared-%d@example.test", i))
		require.NoError(t, err)
	}
	var handles []string
	require.NoError(t, tx.QueryRow(ctx, `SELECT array_agg(handle ORDER BY created_at,id) FROM entity
 WHERE entity_type='user' AND parent_id=platform_id() AND handle LIKE 'shared-name%'`).Scan(&handles))
	want := []string{"shared-name"}
	for i := 1; i < 40; i++ {
		want = append(want, fmt.Sprintf("shared-name-%d", i))
	}
	require.Equal(t, want, handles, "the first free candidate in order, across window boundaries")
	calls := func() (n int64) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT COALESCE(pg_stat_get_xact_function_calls('handle_allowed'::regproc),0)`).Scan(&n))
		return n
	}
	before := calls()
	var handle string
	require.NoError(t, tx.QueryRow(ctx, `SELECT mint_handle('user',platform_id(),'Shared Name')`).Scan(&handle))
	require.Equal(t, "shared-name-40", handle)
	require.EqualValues(t, 1, calls()-before, "taken candidates are read as a set, not admitted one by one")
}
