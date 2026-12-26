package main

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

// roleAuditEntry is one audit_entry row as the role-change audit tests read it.
type roleAuditEntry struct {
	Action, Outcome, Role, Rule string
	Initiator                   uuid.UUID
}

// roleAuditUser makes an active user holding the given platform roles.
func roleAuditUser(t *testing.T, f *documentFixture, platformRoles ...string) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	name := "role-audit-" + uuid.NewString()
	var user uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'Role','Audit','Role Audit')->>'user_id')::uuid`,
		name, name+"@test.invalid").Scan(&user))
	for _, role := range platformRoles {
		_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),$2::text::authz_credential_role)`, user, role)
		require.NoError(t, err)
	}
	return user
}

// roleAuditEntries are the subject's entries of the category, oldest first.
func roleAuditEntries(t *testing.T, f *documentFixture, subject uuid.UUID, category string) []roleAuditEntry {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `SELECT action,outcome,coalesce(initiator_role,''),coalesce(payload->>'rejectedRule',''),
 coalesce(initiator_id,'00000000-0000-0000-0000-000000000000'::uuid)
 FROM audit_entry WHERE subject_id=$1 AND category=$2 ORDER BY created_at,id`, subject, category)
	require.NoError(t, err)
	entries, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (roleAuditEntry, error) {
		var e roleAuditEntry
		return e, row.Scan(&e.Action, &e.Outcome, &e.Role, &e.Rule, &e.Initiator)
	})
	require.NoError(t, err)
	return entries
}

// roleAuditHeld is the actor's unexpired roles on the resource, by name.
func roleAuditHeld(t *testing.T, f *documentFixture, actor, resource uuid.UUID) []string {
	t.Helper()
	var roles []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT coalesce(array_agg(role::text ORDER BY role::text),'{}') FROM credential
 WHERE actor_id=$1 AND resource_id=$2 AND (expires_at IS NULL OR expires_at>now())`, actor, resource).Scan(&roles))
	return roles
}

func roleAuditSetPlatformRole(t *testing.T, f *documentFixture, caller, actor uuid.UUID, role string, held bool) []string {
	t.Helper()
	var data struct{ SetPlatformRole uuid.UUID }
	return f.call(t, caller, `mutation($actor:UUID!,$role:String!,$held:Boolean!){setPlatformRole(actor:$actor,role:$role,held:$held)}`,
		map[string]any{"actor": actor, "role": role, "held": held}, &data)
}

func roleAuditLeave(t *testing.T, f *documentFixture, caller, resource uuid.UUID, role string) []string {
	t.Helper()
	var data any
	return f.call(t, caller, `mutation($resource:UUID!,$role:String){leave(resource:$resource,role:$role){viewer{id}}}`,
		map[string]any{"resource": resource, "role": role}, &data)
}

func roleAuditSetRoles(t *testing.T, f *documentFixture, caller, resource, actor uuid.UUID, roles ...string) []string {
	t.Helper()
	var data any
	return f.call(t, caller, `mutation($resource:UUID!,$actor:UUID!,$roles:[String!]!){setRoles(resource:$resource,actor:$actor,roles:$roles){node{id}}}`,
		map[string]any{"resource": resource, "actor": actor, "roles": append([]string{}, roles...)}, &data)
}

// roleAuditRaiseRolesAdminMinimum sets the roles-admin holder minimum to the current holder count, so removing any
// holder is refused, and restores every row it changed when the test ends.
func roleAuditRaiseRolesAdminMinimum(t *testing.T, f *documentFixture) {
	t.Helper()
	ctx := t.Context()
	const where = `resource_type='platform' AND role::text='roles-admin'`
	rows, err := f.pool.Query(ctx, `SELECT actor_type::text,min_holders FROM credential_allowed_role WHERE `+where)
	require.NoError(t, err)
	type minimum struct {
		ActorType string
		Holders   *int32
	}
	original, err := pgx.CollectRows(rows, pgx.RowToStructByPos[minimum])
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, m := range original {
			_, err := f.pool.Exec(context.Background(), `UPDATE credential_allowed_role SET min_holders=$2 WHERE `+where+` AND actor_type::text=$1`, m.ActorType, m.Holders)
			require.NoError(t, err)
		}
	})
	_, err = f.pool.Exec(ctx, `UPDATE credential_allowed_role SET min_holders=(SELECT count(*) FROM credential
 WHERE resource_id=platform_id() AND role::text='roles-admin' AND (expires_at IS NULL OR expires_at>now())) WHERE `+where)
	require.NoError(t, err)
}

// A committed platform-role change names the platform role that authorised it.
func TestPlatformRoleAuditNamesTheAuthorisingRoleOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	rolesAdmin, usersAdmin, member := roleAuditUser(t, f, "roles-admin"), roleAuditUser(t, f, "users-admin"), roleAuditUser(t, f)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO license_plan(name,scope,tier) VALUES('ACCOUNT_LICENSE_PLUS','account','plus')`)
	require.NoError(t, err)

	require.Empty(t, roleAuditSetPlatformRole(t, f, rolesAdmin, member, "support", true))
	require.Empty(t, roleAuditSetPlatformRole(t, f, rolesAdmin, member, "support", false))
	require.Empty(t, roleAuditSetPlatformRole(t, f, usersAdmin, member, "feature-beta-tester", true))
	require.Equal(t, []roleAuditEntry{
		{Action: "set_platform_roles", Outcome: "committed", Role: "platform_roles_admin", Initiator: rolesAdmin},
		{Action: "set_platform_roles", Outcome: "committed", Role: "platform_roles_admin", Initiator: rolesAdmin},
		{Action: "set_platform_roles", Outcome: "committed", Role: "platform_users_admin", Initiator: usersAdmin},
	}, roleAuditEntries(t, f, member, "platform_role_assignment"))
}

// The four rule refusals of a platform-role change are recorded, alone, with the error returned as before.
// A refusal by privilege and a leave of an unheld role write nothing.
func TestRefusedPlatformRoleChangeIsRecordedOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	platform := entity.PlatformID
	refused := func(t *testing.T, subject, caller uuid.UUID, action, role string) string {
		t.Helper()
		entries := roleAuditEntries(t, f, subject, "platform_role_assignment")
		require.Len(t, entries, 1)
		require.Equal(t, roleAuditEntry{Action: action, Outcome: "refused", Role: role, Initiator: caller, Rule: entries[0].Rule}, entries[0])
		return entries[0].Rule
	}

	t.Run("audit_reader_exclusive", func(t *testing.T) {
		caller, target := roleAuditUser(t, f, "roles-admin"), roleAuditUser(t, f, "support")
		require.Equal(t, []string{"VALIDATION"}, roleAuditSetPlatformRole(t, f, caller, target, "audit-reader", true))
		require.Equal(t, []string{"support"}, roleAuditHeld(t, f, target, platform))
		require.Contains(t, refused(t, target, caller, "set_platform_roles", "platform_roles_admin"), "audit-reader")
	})
	t.Run("self_change", func(t *testing.T) {
		caller := roleAuditUser(t, f, "roles-admin")
		require.Equal(t, []string{"FORBIDDEN"}, roleAuditSetPlatformRole(t, f, caller, caller, "support", true))
		require.Equal(t, []string{"roles-admin"}, roleAuditHeld(t, f, caller, platform))
		require.Contains(t, refused(t, caller, caller, "set_platform_roles", ""), "oneself")
	})
	t.Run("holder_minimum", func(t *testing.T) {
		caller, target := roleAuditUser(t, f, "roles-admin"), roleAuditUser(t, f, "roles-admin")
		roleAuditRaiseRolesAdminMinimum(t, f)
		require.Equal(t, []string{"VALIDATION"}, roleAuditSetPlatformRole(t, f, caller, target, "roles-admin", false))
		require.Equal(t, []string{"roles-admin"}, roleAuditHeld(t, f, target, platform))
		require.Contains(t, refused(t, target, caller, "set_platform_roles", "platform_roles_admin"), "holder")
	})
	t.Run("step_down", func(t *testing.T) {
		caller := roleAuditUser(t, f, "roles-admin")
		roleAuditRaiseRolesAdminMinimum(t, f)
		require.Equal(t, []string{"VALIDATION"}, roleAuditLeave(t, f, caller, platform, "roles-admin"))
		require.Equal(t, []string{"roles-admin"}, roleAuditHeld(t, f, caller, platform))
		require.Contains(t, refused(t, caller, caller, "leave", ""), "holder")
	})
	t.Run("no_privilege_writes_nothing", func(t *testing.T) {
		caller, target := roleAuditUser(t, f, "users-admin"), roleAuditUser(t, f)
		require.Equal(t, []string{"NOT_FOUND"}, roleAuditSetPlatformRole(t, f, caller, target, "support", true))
		require.Empty(t, roleAuditHeld(t, f, target, platform))
		require.Empty(t, roleAuditEntries(t, f, target, "platform_role_assignment"))
	})
	t.Run("leave_unheld_writes_nothing", func(t *testing.T) {
		caller := roleAuditUser(t, f, "support")
		require.Equal(t, []string{"VALIDATION"}, roleAuditLeave(t, f, caller, platform, "roles-admin"))
		require.Equal(t, []string{"support"}, roleAuditHeld(t, f, caller, platform))
		require.Empty(t, roleAuditEntries(t, f, caller, "platform_role_assignment"))
	})
}

// An organisation role change names Support when Support made it, and nothing when the organisation's own admin did.
func TestOrganizationRoleChangeNamesSupportOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	support, organizationAdmin := roleAuditUser(t, f, "support"), roleAuditUser(t, f)
	var organization uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization($1,'Role audit organization',p_created_by=>$2)->>'organization_id')::uuid`,
		"role-audit-"+uuid.NewString(), organizationAdmin).Scan(&organization))
	associate := func(t *testing.T, roles ...string) uuid.UUID {
		t.Helper()
		member := roleAuditUser(t, f)
		for _, role := range append([]string{"associate"}, roles...) {
			_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,$3::text::authz_credential_role)`, member, organization, role)
			require.NoError(t, err)
		}
		return member
	}
	setRoles := func(t *testing.T, caller, member uuid.UUID, role string) {
		t.Helper()
		require.Empty(t, roleAuditSetRoles(t, f, caller, organization, member, "associate", "admin"))
		require.Empty(t, roleAuditSetRoles(t, f, caller, organization, member, "associate"))
		require.Empty(t, roleAuditSetRoles(t, f, caller, organization, member))
		entry := roleAuditEntry{Action: "set_roles", Outcome: "committed", Role: role, Initiator: caller}
		require.Equal(t, []roleAuditEntry{entry, entry, entry}, roleAuditEntries(t, f, member, "organization_administration"))
	}

	t.Run("support_promotes", func(t *testing.T) {
		setRoles(t, support, associate(t), "platform_support")
	})
	t.Run("organization_admin_promotes", func(t *testing.T) {
		setRoles(t, organizationAdmin, associate(t), "")
	})
	t.Run("refused_organization_change_writes_nothing", func(t *testing.T) {
		owner := associate(t, "owner")
		require.Equal(t, []string{"ORGANIZATION_OWNER_REQUIRED"}, roleAuditSetRoles(t, f, support, organization, owner, "associate"))
		require.Equal(t, []string{"associate", "owner"}, roleAuditHeld(t, f, owner, organization))
		require.Empty(t, roleAuditEntries(t, f, owner, "organization_administration"))
	})
}

// A refused platform-role change is answered with the refusal when the record of it cannot be written: the caller is told
// why, not that the platform failed, and nothing changed.
func TestPlatformRoleRefusalIsAnsweredWhenItsAuditCannotBeWrittenOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	platform := entity.PlatformID
	caller, target := roleAuditUser(t, f, "roles-admin"), roleAuditUser(t, f, "roles-admin")
	roleAuditRaiseRolesAdminMinimum(t, f)
	_, err := f.pool.Exec(t.Context(), `ALTER TABLE audit_entry RENAME TO audit_entry_unavailable`)
	require.NoError(t, err)
	require.Equal(t, []string{"VALIDATION"}, roleAuditSetPlatformRole(t, f, caller, target, "roles-admin", false))
	require.Equal(t, []string{"roles-admin"}, roleAuditHeld(t, f, target, platform))
}
