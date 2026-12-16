package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

func TestOrganizationCreatorSeed(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var creator uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Creator','Seed','Creator seed')->>'user_id')::uuid`, uuid.NewString()+"@example.test").Scan(&creator))
	require.NoError(t, tx.Commit(ctx))

	var committedOrg, committedAccount uuid.UUID
	for _, scenario := range []string{"commit", "rollback", "duplicate_organization", "duplicate_account"} {
		t.Run(scenario, func(t *testing.T) {
			tx, err := pool.Begin(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
			org, account := uuid.New(), uuid.New()
			if scenario == "duplicate_organization" {
				org = committedOrg
			}
			if scenario == "duplicate_account" {
				account = committedAccount
			}
			var gotOrg, gotAccount uuid.UUID
			err = tx.QueryRow(t.Context(), `SELECT (g->>'organization_id')::uuid,(g->>'account_id')::uuid
FROM (SELECT create_organization(NULL,'Creator seed organization',p_created_by=>$1,p_id=>$2,p_account_id=>$3) g) created`, creator, org, account).Scan(&gotOrg, &gotAccount)
			if scenario == "duplicate_organization" || scenario == "duplicate_account" {
				var state *pgconn.PgError
				require.ErrorAs(t, err, &state)
				require.Equal(t, "23505", state.Code)
				require.NoError(t, tx.Rollback(t.Context()))
				absent := account
				if scenario == "duplicate_account" {
					absent = org
				}
				var remains bool
				require.NoError(t, pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM entity WHERE id=$1)`, absent).Scan(&remains))
				require.False(t, remains)
				return
			}
			require.NoError(t, err)
			require.Equal(t, org, gotOrg)
			require.Equal(t, account, gotAccount)
			var roles []string
			require.NoError(t, tx.QueryRow(t.Context(), `SELECT array_agg(role::text ORDER BY role::text) FROM credential WHERE actor_id=$1 AND resource_id=$2`, creator, org).Scan(&roles))
			require.Equal(t, []string{"admin", "associate"}, roles)
			var graphOK bool
			require.NoError(t, tx.QueryRow(t.Context(), `SELECT
 (SELECT count(*)=0 FROM credential WHERE resource_id=$1 AND role::public.authz_relation='owner'::public.authz_relation)
 AND EXISTS(SELECT FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::public.authz_relation='owner'::public.authz_relation)
 AND EXISTS(SELECT FROM credential WHERE actor_id=$3 AND resource_id=$2 AND role::public.authz_relation='admin'::public.authz_relation)
 AND EXISTS(SELECT FROM entity WHERE id=$1 AND entity_type='organization' AND parent_id=platform_id() AND created_by=$3)
 AND EXISTS(SELECT FROM entity WHERE id=$2 AND entity_type='account' AND parent_id=$1 AND created_by=$3)
 AND EXISTS(SELECT FROM organization WHERE id=$1)
 AND EXISTS(SELECT FROM account WHERE id=$2)
 AND EXISTS(SELECT FROM profile WHERE entity_id=$1)
 AND (SELECT count(*)=2 FROM storage_bucket WHERE entity_id=ANY(ARRAY[$1,$2]::uuid[]))
 AND NOT EXISTS(SELECT FROM license_plan p WHERE p.enabled AND p.scope='account' AND 'organization'::public.authz_entity_type=ANY(p.auto_assign_to)
  AND NOT EXISTS(SELECT FROM plan_assignment a WHERE a.plan_id=p.id AND a.target_entity_id=$2 AND a.expires_at IS NULL))`, org, account, creator).Scan(&graphOK))
			require.True(t, graphOK)
			if scenario == "rollback" {
				require.NoError(t, tx.Rollback(t.Context()))
				var remnants int
				require.NoError(t, pool.QueryRow(t.Context(), `SELECT
 (SELECT count(*) FROM entity WHERE id=ANY($1::uuid[]))+
 (SELECT count(*) FROM credential WHERE resource_id=ANY($1::uuid[]) OR actor_id=ANY($1::uuid[]))+
 (SELECT count(*) FROM plan_assignment WHERE target_entity_id=ANY($1::uuid[]))+
 (SELECT count(*) FROM storage_bucket WHERE entity_id=ANY($1::uuid[]))+
 (SELECT count(*) FROM profile WHERE entity_id=ANY($1::uuid[]))`, []uuid.UUID{org, account}).Scan(&remnants))
				require.Zero(t, remnants)
				return
			}
			require.NoError(t, tx.Commit(t.Context()))
			committedOrg, committedAccount = org, account
			var ownerless bool
			require.NoError(t, pool.QueryRow(t.Context(), `SELECT NOT EXISTS(SELECT FROM credential WHERE resource_id=$1 AND role::public.authz_relation='owner'::public.authz_relation)`, org).Scan(&ownerless))
			require.True(t, ownerless)
		})
	}
}
