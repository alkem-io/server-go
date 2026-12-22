package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

// The missing-path case deletes a type-level declaration, which the kernel builds once per backend,
// so it is asked on a fresh backend whose first build happens with the deletion in effect.
func TestV01ServedDomainUsesArchivedRulesAndRefusesMissingPath(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	var actor, account uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (v->>'user_id')::uuid,(v->>'account_id')::uuid
 FROM (SELECT create_user_graph(NULL,$1,'Domain','Witness','Domain witness') AS v) fixture`, uuid.NewString()+"@example.test").Scan(&actor, &account))
	var root, archived uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Active root',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',$1,'00000000-0000-0000-0000-00000000000b')`, account).Scan(&root))
	// The archived root leaves ordinary actors without a local grant.
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Archived root',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"archived"}',$1,'00000000-0000-0000-0000-00000000000b')`, account).Scan(&archived))
	require.NoError(t, tx.Commit(ctx))
	fresh, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	require.NoError(t, err)
	defer func() { _ = fresh.Close(context.Background()) }()
	for _, tc := range []struct {
		name        string
		target      uuid.UUID
		allowed     bool
		missingPath bool
	}{
		{"active root", root, true, false},
		{"archived root", archived, false, false},
		{"active root with an undeclared path", root, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var query pgx.Tx
			if tc.missingPath {
				query, err = fresh.Begin(ctx)
			} else {
				query, err = pool.Begin(ctx)
			}
			require.NoError(t, err)
			defer func() { _ = query.Rollback(context.Background()) }()
			_, err = query.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, actor.String())
			require.NoError(t, err)
			if tc.missingPath {
				_, err := query.Exec(ctx, `DELETE FROM public.authz_path_step WHERE relation='ancestors'`)
				require.NoError(t, err)
			}
			var allowed bool
			err = query.QueryRow(ctx, `SELECT allowed FROM public.authz_evaluate(
    ARRAY[ROW($1,'READ')::public.authz_demand],false)`, tc.target).Scan(&allowed)
			if tc.missingPath {
				var unsupported *pgconn.PgError
				require.ErrorAs(t, err, &unsupported)
				require.Equal(t, "0A000", unsupported.Code)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.allowed, allowed)
			}
		})
	}
}
