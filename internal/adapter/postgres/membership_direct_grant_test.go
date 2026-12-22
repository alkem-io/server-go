package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestDirectGrantUsesSelectedActorAndParentDeclaration(t *testing.T) {
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	var owner, account, root, child, contributor uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Direct','Owner','Direct owner') g) graph`, uuid.NewString()+"@example.test").Scan(&owner, &account))
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Direct root',
 '{"allow_subspaces":true,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',$1,$2)`,
		account, owner).Scan(&root))
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph($1,NULL,'Direct child',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"parent_rights_policy":"closed"}',NULL,$2)`, root, owner).Scan(&child))
	require.NoError(t, tx.QueryRow(ctx, `SELECT (create_agent_graph($1,NULL,'Direct contributor',
 'generic','{}','none',NULL,p_created_by=>$2)->>'agent_id')::uuid`, account, owner).Scan(&contributor))
	q := sqlc.New(tx)
	for _, cell := range []struct {
		name      string
		resource  uuid.UUID
		role      string
		actorType *string
		want      []string
	}{
		{"root contributor", root, "member", new("virtual_contributor"), []string{"ASSIGN_VC_FROM_ACCOUNT"}},
		{"root user", root, "member", new("user"), []string{"ASSIGN"}},
		{"root organization", root, "member", new("organization"), []string{"ASSIGN"}},
		{"root untyped", root, "member", nil, []string{"ASSIGN"}},
		{"unknown actor type", root, "member", new("missing"), []string{"ASSIGN"}},
		{"child contributor", child, "member", new("virtual_contributor"), []string{"ASSIGN"}},
		{"root lead", root, "lead", new("virtual_contributor"), []string{"GRANT"}},
		{"invalid role", root, "missing", new("virtual_contributor"), nil},
		{"invalid untyped role", root, "missing", nil, nil},
	} {
		t.Run(cell.name, func(t *testing.T) {
			privileges, err := q.RoleGrantPrivileges(ctx, sqlc.RoleGrantPrivilegesParams{
				Resource: cell.resource, Role: cell.role, ActorType: cell.actorType,
			})
			require.NoError(t, err)
			require.ElementsMatch(t, cell.want, privileges)
		})
	}
	for _, cell := range []struct {
		resource uuid.UUID
		want     string
	}{
		{root, "ASSIGN_VC_FROM_ACCOUNT"},
		{child, "ASSIGN"},
	} {
		roles, err := q.RoleChangeRoles(ctx, sqlc.RoleChangeRolesParams{Resource: cell.resource, Target: contributor, Roles: []string{"member"}})
		require.NoError(t, err)
		require.Len(t, roles, 1)
		require.Equal(t, cell.want, roles[0].GrantPrivilege)
		require.Equal(t, "GRANT", roles[0].RevokePrivilege)
		candidates, err := q.DirectCandidates(ctx, sqlc.DirectCandidatesParams{Resource: cell.resource, Role: "member", ActorType: new("virtual_contributor")})
		require.NoError(t, err)
		if cell.resource == root {
			require.Len(t, candidates, 1)
			require.Equal(t, contributor, candidates[0].ID)
			require.Equal(t, cell.want, candidates[0].GrantPrivilege)
		} else {
			require.Empty(t, candidates)
		}
	}
}
