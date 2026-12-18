package graphql_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// respondToRequest takes no acting identity (BRIEF-act-as-v4 F1): an invitation addressed to an organization or a VC
// is answered under the legacy-parity privileges of its account admins (grant_rule stamped #379-381 over the
// invited_account path; invitation.service.authorization.ts:69-108). The VC's account admin accepts its VC's
// invitation and the VC becomes the member; another account's admin, an organization associate and a stranger are
// refused and the invitations stay open.
func TestInvitationsToActorsAreAnsweredByTheirAccountAdminsOnly(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	keeper, keeperAccount := inviteUser(t, f.pool, "Kim Keeper")
	other, otherAccount := inviteUser(t, f.pool, "Oto Other")
	stranger, _ := inviteUser(t, f.pool, "Sam Stranger")
	associate, _ := inviteUser(t, f.pool, "Ali Associate")
	orgAdmin, _ := inviteUser(t, f.pool, "Olga Orgadmin")
	organization := inviteOrganization(t, f.pool, orgAdmin, "Answering org")
	vc := func(account, creator uuid.UUID) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (create_agent_graph($1,NULL,'Invited VC','generic','{}','none',p_created_by=>$2)->>'agent_id')::uuid`,
			account, creator).Scan(&id))
		return id
	}
	mine, theirs := vc(keeperAccount, keeper), vc(otherAccount, other)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,role,resource_id) VALUES($1,'associate',$2)`, associate, organization)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `WITH p AS (INSERT INTO license_plan(name,scope) VALUES($1,'space') RETURNING id),
	 e AS (INSERT INTO plan_entitlement(plan_id,entitlement) SELECT id,'space-flag-virtual-contributor-access' FROM p)
	 INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$2 FROM p`, "vc-access-"+uuid.NewString(), f.space) // inviting a VC needs it (legacy M:489-499)
	require.NoError(t, err)
	outcomes := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{mine, theirs, organization}})
	request := map[uuid.UUID]uuid.UUID{}
	for _, outcome := range outcomes {
		require.Equal(t, "SENT", outcome.Outcome)
		request[*outcome.Actor] = outcome.Request.ID
	}
	pending := func(caller uuid.UUID) []uuid.UUID {
		t.Helper()
		result := f.do(t, caller, `{ viewer { pendingInvitations { id availableEvents } } }`, nil)
		require.Empty(t, result.Errors)
		var data struct {
			Viewer struct {
				PendingInvitations []struct {
					ID              uuid.UUID
					AvailableEvents []string
				}
			}
		}
		require.NoError(t, json.Unmarshal(result.Data, &data))
		ids := make([]uuid.UUID, 0, len(data.Viewer.PendingInvitations))
		for _, invitation := range data.Viewer.PendingInvitations {
			require.Contains(t, invitation.AvailableEvents, "accept")
			ids = append(ids, invitation.ID)
		}
		return ids
	}
	require.Equal(t, []uuid.UUID{request[mine]}, pending(keeper))
	require.Equal(t, []uuid.UUID{request[theirs]}, pending(other))
	require.Empty(t, pending(stranger))
	for _, refused := range []struct{ caller, addressee uuid.UUID }{
		{other, mine}, {stranger, mine}, {keeper, theirs}, {associate, organization}, {stranger, organization},
	} {
		answer := f.do(t, refused.caller, respondMutation, map[string]any{"id": request[refused.addressee], "event": "accept"})
		require.Contains(t, []string{"FORBIDDEN", "NOT_FOUND"}, answer.code(t))
		require.NotContains(t, f.roles(t, refused.addressee), "member")
	}
	answer := f.do(t, f.admin, respondMutation, map[string]any{"id": request[organization], "event": "reject"})
	require.Equal(t, "FORBIDDEN", answer.code(t))
	require.Equal(t, "REJECTED", f.respond(t, other, request[theirs], "reject").RespondToRequest.Request.State)
	require.Equal(t, "ACCEPTED", f.respond(t, keeper, request[mine], "accept").RespondToRequest.Request.State)
	require.Equal(t, []string{"member"}, f.roles(t, mine))
	require.Empty(t, pending(keeper))
	require.Equal(t, "ACCEPTED", f.respond(t, orgAdmin, request[organization], "accept").RespondToRequest.Request.State)
	require.Equal(t, []string{"member"}, f.roles(t, organization))
	require.NotContains(t, f.roles(t, theirs), "member")
}

func TestOrganizationInvitationDeclineRequiresInviteeConsent(t *testing.T) {
	f := newInviteFixture(t)
	orgAdmin, _ := inviteUser(t, f.pool, "Org Admin")
	organization := inviteOrganization(t, f.pool, orgAdmin, "Inviting organization")
	invitee, _ := inviteUser(t, f.pool, "Invited User")
	answer := f.do(t, orgAdmin, inviteMutation, map[string]any{"resource": organization, "input": map[string]any{"actors": []uuid.UUID{invitee}}})
	require.Empty(t, answer.Errors)
	var sent struct{ Invite []inviteOutcome }
	require.NoError(t, json.Unmarshal(answer.Data, &sent))
	require.Equal(t, "SENT", sent.Invite[0].Outcome)
	request := sent.Invite[0].Request.ID
	answer = f.do(t, orgAdmin, respondMutation, map[string]any{"id": request, "event": "reject"})
	require.Equal(t, "FORBIDDEN", answer.code(t))
	require.Equal(t, "REJECTED", f.respond(t, invitee, request, "reject").RespondToRequest.Request.State)
}
