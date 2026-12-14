package graphql_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// An organization invitation that offers more than the associate role grants the extra role on accept while the offering
// actor still holds INVITE on the organization, as the organization's admins and the platform's Support do, and withholds it
// as standing_lost once the offerer no longer does.
func TestOrganizationInvitationExtraRoleFollowsTheOfferersStanding(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	ctx := t.Context()
	orgAdmin, _ := inviteUser(t, f.pool, "Oona Orgadmin")
	org := inviteOrganization(t, f.pool, orgAdmin, "Offer org")
	coreCtx, creation, core := coreCreation(t, f.pool)

	// The invitation offers associate and admin; an organization invitation grants no credential until it is accepted.
	offer := func(offerer uuid.UUID) (invitee, request uuid.UUID) {
		t.Helper()
		invitee, _ = inviteUser(t, f.pool, "Ivo Invitee")
		request = uuid.Must(uuid.NewV7())
		_, err := f.pool.Exec(ctx, `SELECT create_membership_request($1,$2,'membership_invitation',$3,NULL,
 ARRAY['associate','admin']::public.authz_credential_role[],NULL,'[]'::jsonb,NULL,$4,now(),NULL,false)`, request, org, invitee, offerer)
		require.NoError(t, err)
		return invitee, request
	}
	held := func(actor uuid.UUID) (roles []string) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT COALESCE(array_agg(role::text ORDER BY role::text),'{}')
 FROM credential WHERE actor_id=$1 AND resource_id=$2`, actor, org).Scan(&roles))
		return roles
	}
	accept := func(invitee, request uuid.UUID) []struct{ Role, Reason string } {
		t.Helper()
		answer := f.respond(t, invitee, request, "accept")
		require.Equal(t, "ACCEPTED", answer.RespondToRequest.Request.State)
		return answer.RespondToRequest.Request.WithheldRoles
	}

	// An organization admin's offer is granted on accept.
	invitee, request := offer(orgAdmin)
	require.Empty(t, accept(invitee, request))
	require.Equal(t, []string{"admin", "associate"}, held(invitee))

	// Support's offer is granted.
	support, _ := inviteUser(t, f.pool, "Sue Support")
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'support')`, support)
	require.NoError(t, err)
	invitee, request = offer(support)
	require.Empty(t, accept(invitee, request))
	require.Equal(t, []string{"admin", "associate"}, held(invitee))

	// An offer whose offerer lost admin before the accept keeps the entry role and withholds the extra one.
	former, _ := inviteUser(t, f.pool, "Fay Former")
	require.NoError(t, creation.AssignRole(coreCtx, core, former, org, "associate"))
	require.NoError(t, creation.AssignRole(coreCtx, core, former, org, "admin"))
	invitee, request = offer(former)
	_, err = f.pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='admin'`, former, org)
	require.NoError(t, err)
	require.Equal(t, []struct{ Role, Reason string }{{"admin", "STANDING_LOST"}}, accept(invitee, request))
	require.Equal(t, []string{"associate"}, held(invitee))
}
