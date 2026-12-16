package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMembershipAdmissionChecksEveryAncestorBeyondTheImmediateParent(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	var actor uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Ancestor','Member','Ancestor Member')->>'user_id')::uuid`, uuid.NewString()+"@example.test").Scan(&actor))
	var root, parent, leaf uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Root','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',(SELECT id FROM entity WHERE entity_type='account' AND parent_id=$2),'00000000-0000-0000-0000-00000000000b')`, "ancestor-"+uuid.NewString(), actor).Scan(&root))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph($1,'parent','Parent','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false}',NULL,'00000000-0000-0000-0000-00000000000b')`, root).Scan(&parent))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph($1,'leaf','Leaf','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false}',NULL,'00000000-0000-0000-0000-00000000000b')`, parent).Scan(&leaf))
	t.Run("preview placements", func(t *testing.T) {
		q := sqlc.New(pool)
		path, err := q.MembershipMissingAncestors(ctx, sqlc.MembershipMissingAncestorsParams{
			Resource: leaf, Actor: actor, EntryRole: "member", IncludePath: true,
		})
		require.NoError(t, err)
		require.Len(t, path, 3)
		require.Equal(t, []uuid.UUID{root, parent, leaf}, []uuid.UUID{path[0].ID, path[1].ID, path[2].ID})
		rows, err := q.RoleCapacity(ctx, sqlc.RoleCapacityParams{Resources: []uuid.UUID{root, parent, leaf},
			Actor: actor, Role: "member", Modes: []string{"", "", "join"}})
		require.NoError(t, err)
		require.Len(t, rows, 3)
	})
	// The chain is deliberately incomplete only inside this uncommitted unit.
	// Queue the leaf first so its deferred check runs before the parent;
	// every trigger stays enabled and the failed unit admits no credentials.
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member'),($1,$3,'member')`, actor, leaf, parent)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SET CONSTRAINTS credential_membership_chain IMMEDIATE`)
	var state *pgconn.PgError
	require.ErrorAs(t, err, &state)
	require.Equal(t, "AKR04", state.Code)
	require.NoError(t, tx.Rollback(ctx))
	var granted bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM credential WHERE actor_id=$1 AND resource_id=$2)`, actor, leaf).Scan(&granted))
	require.False(t, granted)
}

func TestFreshUserCanAcceptSpaceInvitation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	creator := app.Creation{Repo: NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())}
	coreCtx := app.WithActor(ctx, app.ActorContext{Requester: captureCore, Effective: captureCore})
	invitee, err := creator.CreateUser(coreCtx, entity.PlatformID, captureCore, app.NewUser{
		Email: uuid.NewString() + "@example.test", FirstName: "Fresh", LastName: "Invitee",
		Profile: app.CreationProfile{Name: "Fresh invitee"},
	})
	require.NoError(t, err)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	var host, account, space, invitation uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Space','Host','Space host') g) graph`, uuid.NewString()+"@example.test").Scan(&host, &account))
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Invitation space',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',$1,$2)`,
		account, host).Scan(&space))
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_membership_request(uuidv7(),$1,'membership_invitation',$2,NULL,
 ARRAY['member']::public.authz_credential_role[],NULL,NULL,NULL,$3,now(),NULL,false)`, space, invitee, host).Scan(&invitation))
	var unrelated uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Unrelated','User','Unrelated user')->>'user_id')::uuid`,
		uuid.NewString()+"@example.test").Scan(&unrelated))

	for _, cell := range []struct {
		name    string
		actor   uuid.UUID
		allowed bool
	}{
		{"newly registered invitee", invitee, true},
		{"unrelated account admin", unrelated, false},
	} {
		t.Run(cell.name, func(t *testing.T) {
			_, err := tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, cell.actor.String())
			require.NoError(t, err)
			var allowed bool
			require.NoError(t, tx.QueryRow(ctx, `SELECT allowed FROM public.authz_evaluate(
 ARRAY[ROW($1,'ROLESET_ENTRY_ROLE_INVITE_ACCEPT')]::public.authz_demand[])`, invitation).Scan(&allowed))
			require.Equal(t, cell.allowed, allowed)
		})
	}
}
