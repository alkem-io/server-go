package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

func TestAuthorizationEntryNormalizesDemandPairs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	var actor uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='anonymous'`).Scan(&actor))
	_, err = tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, actor.String())
	require.NoError(t, err)

	const pairs = `SELECT id,p FROM (VALUES (platform_id()), (bound_actor())) n(id),
 unnest('{READ,READ_META}'::authz_privilege[]) p`
	var sorted, shuffled []string
	require.NoError(t, tx.QueryRow(ctx, `SELECT ARRAY(SELECT ROW(r.*)::text
 FROM public.authz_evaluate(ARRAY(SELECT ROW(id,p)::authz_demand FROM (`+pairs+`) q ORDER BY id,p)) r
 ORDER BY r.target,r.privilege)`).Scan(&sorted))
	require.NoError(t, tx.QueryRow(ctx, `SELECT ARRAY(SELECT ROW(r.*)::text
 FROM public.authz_evaluate(ARRAY(SELECT ROW(id,p)::authz_demand FROM (`+pairs+`) q
 CROSS JOIN generate_series(1,2) g ORDER BY g,id DESC,p DESC)) r)`).Scan(&shuffled))
	require.Len(t, sorted, 4)
	require.Equal(t, sorted, shuffled)
}

func TestAuthorizationEntryRefusals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	requester := witnessUser(t, ctx, tx, "Requester")
	effective := witnessUser(t, ctx, tx, "Effective")
	var platform uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))

	const evaluate = `SELECT * FROM public.authz_evaluate('{}'::authz_demand[])`
	for _, tc := range []struct {
		name, query, code, detail string
		requester                 uuid.UUID
	}{
		{name: "unbound", query: evaluate, code: "AKZ01"},
		{name: "non-actor requester", query: evaluate, code: "AKZ01", requester: platform},
		{name: "delegation denied", query: evaluate, code: "42501", detail: "authz_acting_admission_denied", requester: requester},
		{name: "null proof mode", query: `SELECT * FROM public.authz_evaluate('{}',NULL)`, code: "22023", requester: effective},
		{name: "null array", query: `SELECT * FROM public.authz_evaluate(NULL)`, code: "22023", requester: effective},
		{name: "null element", query: `SELECT * FROM public.authz_evaluate('{NULL}')`, code: "22023", requester: effective},
		{name: "null target", query: `SELECT * FROM public.authz_evaluate(ARRAY[ROW(NULL,'READ')::authz_demand])`, code: "22023", requester: effective},
		{name: "null privilege", query: `SELECT * FROM public.authz_evaluate(ARRAY[ROW(platform_id(),NULL)::authz_demand])`, code: "22023", requester: effective},
		{name: "foreign file identity", query: `SELECT * FROM public.file_read_set(platform_id(),'{}')`, code: "0A000", requester: effective},
	} {
		t.Run(tc.name, func(t *testing.T) {
			test, err := tx.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = test.Rollback(ctx) }()
			if tc.requester != uuid.Nil {
				_, err = test.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$2,true)`, tc.requester.String(), effective.String())
				require.NoError(t, err)
			}
			_, err = test.Exec(ctx, tc.query)
			var refusal *pgconn.PgError
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, tc.code, refusal.Code)
			require.Equal(t, tc.detail, refusal.Detail)
		})
	}
}
