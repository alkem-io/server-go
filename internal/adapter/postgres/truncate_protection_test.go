package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

func TestTruncateProtectionCoversFinalStructuralTables(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	t.Run("complete protected set", func(t *testing.T) {
		var exact bool
		require.NoError(t, pool.QueryRow(ctx, `WITH expected AS (
 SELECT DISTINCT t.tgrelid AS id FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid
 WHERE c.relnamespace='public'::regnamespace AND c.relkind IN ('r','p')
   AND NOT t.tgisinternal AND (t.tgtype & 1)=1
 UNION SELECT to_regclass(format('public.%I',specialization_table))
 FROM entity_type_config WHERE specialization_table IS NOT NULL
 -- Delivery retains its explicit truncate guard after removal of the write trigger.
 UNION SELECT 'public.notification_delivery'::regclass
), actual AS (
 SELECT t.tgrelid AS id, (NOT t.tgisinternal AND t.tgtype=34 AND t.tgenabled='O' AND t.tgnargs=0) AS valid
 FROM pg_trigger t WHERE t.tgfoid='reject_truncate()'::regprocedure
)
SELECT NOT EXISTS((SELECT id FROM expected EXCEPT SELECT id FROM actual)
 UNION ALL (SELECT id FROM actual EXCEPT SELECT id FROM expected))
 AND NOT EXISTS(SELECT id FROM actual GROUP BY id HAVING count(*)<>1)
 AND COALESCE((SELECT bool_and(valid) FROM actual),false)`).Scan(&exact))
		require.True(t, exact, "each structurally protected table needs exactly one enabled truncate guard")
	})
	for _, table := range []string{"lifecycle_state", "lifecycle_transition"} {
		t.Run(table, func(t *testing.T) {
			name := pgx.Identifier{"public", table}.Sanitize()
			var before, after int
			require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM "+name).Scan(&before))
			require.Positive(t, before)
			tx, err := pool.Begin(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
			_, err = tx.Exec(ctx, "TRUNCATE "+name+" CASCADE")
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, "AKH07", pgErr.Code)
			require.NoError(t, tx.Rollback(ctx))
			require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM "+name).Scan(&after))
			require.Equal(t, before, after)
		})
	}
}
