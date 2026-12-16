package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

// The native core refuses (42804) a call whose catalog differs from the layout it decodes instead of reading a moved or
// retyped value, on a warm connection too (kernel/SCHEMA-MISMATCH-v1.patch, carried into the plumbing): a renamed or
// retyped input column, an absent input table and a reordered ABI composite. The layout comes back on rollback.
func TestNativeRefusesSchemaMismatch(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	pool := testkit.RegistryDatabase(t)
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.Background()) }()
	const check = `SELECT count(*) FROM public.authz_native_check(public.authz_subject_row((SELECT e.id FROM entity e
 JOIN entity_type_config c ON c.entity_type=e.entity_type WHERE c.is_actor ORDER BY e.id LIMIT 1)),
 ARRAY[ROW(platform_id(),'READ')::public.authz_demand],false)`
	var n int
	require.NoError(t, conn.QueryRow(ctx, check).Scan(&n), "the seeded catalog matches")
	for _, change := range []string{
		`ALTER TABLE public.credential RENAME COLUMN expires_at TO expires_at_moved`,
		`ALTER TABLE public.credential ALTER COLUMN expires_at TYPE timestamp`,
		`ALTER TABLE public.credential RENAME TO credential_moved`,
		`ALTER TYPE public.authz_subject RENAME ATTRIBUTE live TO alive`,
	} {
		tx, err := conn.Begin(ctx)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, change)
		require.NoError(t, err, change)
		_, err = tx.Exec(ctx, check)
		var refused *pgconn.PgError
		require.ErrorAs(t, err, &refused, change)
		require.Equal(t, "42804", refused.Code, change)
		require.Contains(t, refused.Message, "authorization catalog mismatch", change)
		require.NoError(t, tx.Rollback(ctx))
		require.NoError(t, conn.QueryRow(ctx, check).Scan(&n), "restored after "+change)
	}
}
