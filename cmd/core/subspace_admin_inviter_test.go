package main

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestSubspaceAdminHoldsInviterOnTheParentSpaceOverHTTP follows the inviter credential of a subspace's admins through the public
// mutations: it is granted with the admin credential and lets the admin invite into the parent space while the parent allows it,
// it stays while the admin leads another subspace of the same parent, and it goes with the last admin credential, with the
// deleted subspace, and moves with a moved subspace.
func TestSubspaceAdminHoldsInviterOnTheParentSpaceOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	t.Setenv("ELASTICSEARCH_URL", "")
	f := newDocumentFixture(t)
	ctx := t.Context()
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(ctx, statement, args...)
		require.NoError(t, err, statement)
	}
	const facts = `{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"subspace_invites":true,
 "parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}`
	var root uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Inviter root',$2,
 (SELECT id FROM entity WHERE parent_id=$3 AND entity_type='account'),$3)`, "inviter-"+uuid.NewString()[:8], facts, f.admin).Scan(&root))
	subspace := func(parent uuid.UUID) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,$2,'Inviter subspace',$3,NULL,$4)`,
			parent, "sub-"+uuid.NewString()[:8], facts, f.admin).Scan(&id))
		return id
	}
	first, second := subspace(root), subspace(root)
	deeper := subspace(first)
	user := func(role string, member ...uuid.UUID) (id uuid.UUID) {
		t.Helper()
		name := "inviter-" + role + "-" + uuid.NewString()[:8]
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph($1,$1||'@test.invalid','In','Viter',$1)->>'user_id')::uuid`, name).Scan(&id))
		for _, space := range member {
			exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, id, space)
		}
		return id
	}
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'resource-admin')`, f.admin)

	setRoles := func(space, actor uuid.UUID, roles ...string) {
		t.Helper()
		var result struct {
			SetRoles struct{ Node struct{ ID uuid.UUID } }
		}
		roles = append([]string{}, roles...)
		require.Empty(t, f.call(t, f.admin, `mutation($space:UUID!,$actor:UUID!,$roles:[String!]!){
 setRoles(resource:$space,actor:$actor,roles:$roles){node{id}}}`, map[string]any{"space": space, "actor": actor, "roles": roles}, &result), roles)
	}
	inviters := func(actor, space uuid.UUID) (n int) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='inviter'`,
			actor, space).Scan(&n))
		return n
	}
	// invite is what the credential is for: the actor invites a new user into the space, or is refused.
	invite := func(actor, space uuid.UUID) []string {
		t.Helper()
		var result struct{ Invite []struct{ Outcome string } }
		codes := f.call(t, actor, `mutation($space:UUID!,$actor:UUID!){invite(resource:$space,input:{actors:[$actor]}){outcome}}`,
			map[string]any{"space": space, "actor": user("invitee")}, &result)
		if len(codes) == 0 {
			require.Len(t, result.Invite, 1)
			require.Equal(t, "SENT", result.Invite[0].Outcome)
		}
		return codes
	}
	subspaceInvites := func(on bool) {
		exec(`UPDATE entity_fact SET value=ROW('boolean',$2,NULL,NULL)::authz_scalar WHERE entity_id=$1 AND fact_id='subspace_invites'`, root, on)
	}

	// The credential is written with the admin credential whatever the parent's setting says; the setting decides whether it
	// does anything, so it applies at once to admins that already exist, in both directions.
	subspaceInvites(false)
	lead := user("lead", root)
	require.Equal(t, []string{"FORBIDDEN"}, invite(lead, root), "a member of the parent cannot invite")
	setRoles(first, lead, "member", "admin")
	require.Equal(t, 1, inviters(lead, root), "written although the parent does not allow subspace admins to invite")
	require.Equal(t, []string{"FORBIDDEN"}, invite(lead, root), "setting off: refused")
	subspaceInvites(true)
	require.Empty(t, invite(lead, root), "setting turned on after the assignment: allowed, nothing reassigned")
	subspaceInvites(false)
	require.Equal(t, []string{"FORBIDDEN"}, invite(lead, root), "setting turned off again: refused again")
	subspaceInvites(true)
	require.Empty(t, invite(lead, root), "setting on: allowed")

	// Held while the actor administers another subspace of the same parent, revoked with the last admin credential.
	setRoles(second, lead, "member", "admin")
	setRoles(first, lead, "member")
	require.Equal(t, 1, inviters(lead, root))
	require.Empty(t, invite(lead, root))
	setRoles(second, lead, "member")
	require.Zero(t, inviters(lead, root))
	require.Equal(t, []string{"FORBIDDEN"}, invite(lead, root))

	// A deeper subspace's admin is inviter on the subspace above, not on the root.
	nested := user("nested", root)
	setRoles(first, nested, "member")
	setRoles(deeper, nested, "member", "admin")
	require.Equal(t, 1, inviters(nested, first))
	require.Zero(t, inviters(nested, root))
	// Losing the entry role on the parent takes the admin credentials below with it, and the inviter that followed them,
	// although the request keeps the inviter role itself.
	setRoles(first, nested, "inviter")
	require.Zero(t, inviters(nested, first))

	// Deleting the subspace takes the credential with it.
	leaf, doomed := subspace(root), user("doomed", root)
	setRoles(leaf, doomed, "member", "admin")
	require.Equal(t, 1, inviters(doomed, root))
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){deleteSpace(id:$id){deletedId}}`, map[string]any{"id": leaf}, new(any)))
	require.Zero(t, inviters(doomed, root))

	// Moving a subspace moves the credential of its admins to the new parent.
	moved, mover := subspace(root), user("mover", root, first)
	setRoles(moved, mover, "member", "admin")
	require.Equal(t, 1, inviters(mover, root))
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$parent:UUID!){moveSpace(id:$id,parent:$parent){id}}`,
		map[string]any{"id": moved, "parent": first}, new(any)))
	require.Zero(t, inviters(mover, root), "the former parent no longer has this admin as inviter")
	require.Equal(t, 1, inviters(mover, first), fmt.Sprintf("the new parent %s has", first))

	// Moving the subspace to another root removes its admin credentials, and the inviter with them.
	var otherRoot uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Inviter other root',$2,
 (SELECT id FROM entity WHERE parent_id=$3 AND entity_type='account'),$3)`, "inviter-"+uuid.NewString()[:8], facts, f.admin).Scan(&otherRoot))
	crossing, crosser := subspace(root), user("crosser", root)
	setRoles(crossing, crosser, "member", "admin")
	require.Equal(t, 1, inviters(crosser, root))
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$parent:UUID!){moveSpace(id:$id,parent:$parent){id}}`,
		map[string]any{"id": crossing, "parent": otherRoot}, new(any)))
	require.Zero(t, inviters(crosser, root))
	require.Zero(t, inviters(crosser, otherRoot))

	// A subspace's creator administers it, through the creator roles the creation writes, and holds inviter on its parent.
	maker := user("maker", root)
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin')`, maker, root)
	require.Zero(t, inviters(maker, root))
	var template, templateBody uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO template(id,kind)
 VALUES(create_entity_with_profile('template',$1,NULL,'Inviter subspace template',p_created_by=>$2),'space') RETURNING id`, root, f.admin).Scan(&template))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,'inviter-template-body','Inviter template body',$2,NULL,$3)`,
		template, facts, f.admin).Scan(&templateBody))
	postControlsStage(t, &documentFixture{pool: f.pool, space: templateBody, admin: f.admin})
	var created struct {
		CreateSpace struct{ Node struct{ ID uuid.UUID } }
	}
	require.Empty(t, f.call(t, maker, `mutation($input:CreateSpaceInput!){createSpace(input:$input){node{id}}}`, map[string]any{"input": map[string]any{
		"parent": root, "template": template, "blueprint": map[string]any{"v": 1, "root": "s", "nodes": []any{map[string]any{
			"key": "s", "parent": nil, "type": "space", "profile": map[string]any{"display_name": "Created subspace"}}}},
	}}, &created))
	require.NotEqual(t, uuid.Nil, created.CreateSpace.Node.ID)
	require.Equal(t, 1, inviters(maker, root))

	// An imported inviter credential is left alone by a change that is not its holder's admin credential.
	imported := user("imported", root)
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'inviter')`, imported, root)
	setRoles(first, imported, "member")
	setRoles(first, imported)
	require.Equal(t, 1, inviters(imported, root))
}
