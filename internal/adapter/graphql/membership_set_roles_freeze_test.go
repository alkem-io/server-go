package graphql_test

// Witnesses of the seeded role rows: space member rows GRANT, space.direct_grant_existing_role 'member',
// organization 'associate'.

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestSetRolesAdminMakesAMemberLeadAndAdminKeepingTheMemberCredential(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	before := f.roles(t, f.member, f.space)
	response := f.setRoles(t, f.admin, f.space, f.member, "member", "lead", "admin")
	require.Empty(t, response.Errors)
	require.Equal(t, f.space, response.Data.SetRoles.Node.ID)
	require.Equal(t, f.admin, response.Data.SetRoles.Viewer.ID)
	after := f.roles(t, f.member, f.space)
	require.Len(t, after, 3)
	require.Equal(t, before["member"], after["member"])
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM audit_entry WHERE category='space' AND action='set_roles' AND subject_id=$1`, f.member))
	require.Zero(t, f.count(t, `SELECT count(*) FROM outbox WHERE kind='member.joined.v1'`))
	again := f.setRoles(t, f.admin, f.space, f.member, "admin", "lead", "member")
	require.Empty(t, again.Errors)
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM audit_entry WHERE action='set_roles' AND subject_id=$1`, f.member))
}

func TestSetRolesEnforcesTheLeadMaximum(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	require.Empty(t, f.setRoles(t, f.admin, f.space, f.admin, "member", "admin", "lead").Errors)
	require.Empty(t, f.setRoles(t, f.admin, f.space, f.member, "member", "lead").Errors)
	requireCode(t, f.setRoles(t, f.admin, f.space, f.outsider, "member", "lead"), "CONFLICT")
	require.NotContains(t, f.roles(t, f.outsider, f.space), "lead")
}

func TestSetRolesOrganisationAdminCarriesTheAccountAdminAndKeepsTheOwnerFloor(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	f.grant(t, f.member, f.org, "associate")
	f.grant(t, f.outsider, f.org, "associate")
	requireCode(t, f.setRoles(t, f.outsider, f.org, f.member, "associate", "admin"), "FORBIDDEN")
	requireCode(t, f.setRoles(t, f.oowner, f.org, f.stranger, "associate"), "FORBIDDEN")
	require.Empty(t, f.roles(t, f.stranger, f.org))
	require.Empty(t, f.setRoles(t, f.oowner, f.org, f.member, "associate", "admin").Errors)
	require.Contains(t, f.roles(t, f.member, f.orgAccount), "admin")
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM audit_entry WHERE category='organization_administration' AND action='set_roles' AND subject_id=$1`, f.member))
	require.Empty(t, f.setRoles(t, f.oowner, f.org, f.member, "associate").Errors)
	require.NotContains(t, f.roles(t, f.member, f.orgAccount), "admin")
	requireCode(t, f.setRoles(t, f.oowner, f.org, f.oowner, "associate"), "ORGANIZATION_OWNER_REQUIRED")
	require.Contains(t, f.roles(t, f.oowner, f.org), "owner")
}

// grant writes a fixture credential under the catalog fence, outside any intent.

func TestSetRolesOrganizationAdminAndOwnerMaximum(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		role, code      string
		limit, existing int
	}{
		{"admin", "ORGANIZATION_ADMIN_LIMIT_REACHED", 6, 0},
		{"owner", "ORGANIZATION_OWNER_LIMIT_REACHED", 3, 1},
	} {
		t.Run(c.role, func(t *testing.T) {
			f := newSetRolesFixture(t)
			for i := c.existing; i < c.limit; i++ {
				holder, _ := inviteUser(t, f.pool, "Role holder")
				f.grant(t, holder, f.org, "associate")
				require.Empty(t, f.setRoles(t, f.oowner, f.org, holder, "associate", c.role).Errors)
			}
			f.grant(t, f.stranger, f.org, "associate")
			refusal := f.setRoles(t, f.oowner, f.org, f.stranger, "associate", c.role)
			requireCode(t, refusal, c.code)
			require.Equal(t, c.role, refusal.Errors[0].Extensions.Role)
			require.Equal(t, c.limit, refusal.Errors[0].Extensions.Limit)
			require.Equal(t, fmt.Sprintf("the maximum for organization role %q is %d", c.role, c.limit), refusal.Errors[0].Message)
			require.Len(t, f.roles(t, f.stranger, f.org), 1)
			require.Empty(t, f.roles(t, f.stranger, f.orgAccount))
		})
	}
}

func TestSetRolesSupportManagesOnlyExistingUserAssociates(t *testing.T) {
	f := newSetRolesFixture(t)
	f.grant(t, f.admin, entity.PlatformID, "support")
	for _, actor := range []uuid.UUID{f.admin, f.member, f.outsider} {
		f.grant(t, actor, f.org, "associate")
	}
	otherOrg := inviteOrganization(t, f.pool, f.oowner, "Other organization")
	organizationType := "organization"
	for _, caller := range []uuid.UUID{f.admin, f.oowner} {
		// Support lacks ASSIGN. For the owner, direct placement refuses the new
		// holder before the zero cap is checked.
		requireCode(t, f.setRoles(t, caller, f.org, otherOrg, "associate"), "FORBIDDEN")
		requireCode(t, f.setRoles(t, caller, f.org, otherOrg, "associate", "admin"), "FORBIDDEN")

		picker := f.candidates(t, caller, f.org, "admin", 20, nil, nil)
		require.Empty(t, picker.Errors)
		require.NotNil(t, picker.Data)
		candidates := make([]uuid.UUID, 0, len(picker.Data.Candidates.Edges))
		for _, edge := range picker.Data.Candidates.Edges {
			require.Equal(t, "user", edge.Node.ActorType)
			candidates = append(candidates, edge.Node.ID)
		}
		require.Contains(t, candidates, f.member)
		require.NotContains(t, candidates, otherOrg)
		require.NotContains(t, candidates, f.stranger)

		filtered := f.candidates(t, caller, f.org, "admin", 20, nil, &organizationType)
		require.Empty(t, filtered.Errors)
		require.NotNil(t, filtered.Data)
		require.Empty(t, filtered.Data.Candidates.Edges)
	}
	require.Empty(t, f.roles(t, otherOrg, f.org))
	requireCode(t, f.setRoles(t, f.admin, f.org, f.stranger, "associate"), "FORBIDDEN")
	for _, role := range []string{"admin", "owner"} {
		requireCode(t, f.setRoles(t, f.admin, f.org, f.admin, "associate", role), "FORBIDDEN")
		require.Empty(t, f.setRoles(t, f.admin, f.org, f.member, "associate", role).Errors)
		require.Contains(t, f.roles(t, f.member, f.org), role)
		require.Empty(t, f.setRoles(t, f.admin, f.org, f.member, "associate").Errors)
		require.NotContains(t, f.roles(t, f.member, f.org), role)
	}
	require.Empty(t, f.setRoles(t, f.admin, f.org, f.member).Errors)
	require.Empty(t, f.roles(t, f.member, f.org))
	require.Empty(t, f.setRoles(t, f.oowner, f.org, f.outsider, "associate", "admin").Errors)
	f.grant(t, f.member, f.org, "associate")
	require.Empty(t, f.setRoles(t, f.outsider, f.org, f.member, "associate", "admin").Errors)
	require.Empty(t, f.setRoles(t, f.outsider, f.org, f.member).Errors)
	require.Empty(t, f.roles(t, f.member, f.org))
	require.Empty(t, f.setRoles(t, f.outsider, f.org, f.outsider, "associate", "admin", "owner").Errors)
	require.Contains(t, f.roles(t, f.outsider, f.org), "owner")
}
