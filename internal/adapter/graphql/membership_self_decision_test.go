package graphql_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestSupportCannotDecideOwnOrganizationApplication(t *testing.T) {
	f := newInviteFixture(t)
	org := inviteOrganization(t, f.pool, f.admin, "Organization applications")
	support, _ := inviteUser(t, f.pool, "Support applicant")
	other, _ := inviteUser(t, f.pool, "Other applicant")
	f.grant(t, support, entity.PlatformID, "support")

	request := submitMembershipApplication(t, f, support, org)
	for _, step := range []struct {
		state  string
		events []string
	}{
		{"new", []string{"approve", "reject"}},
		{"rejected", []string{"archive", "reopen"}},
	} {
		if step.state == "rejected" {
			require.Equal(t, "REJECTED", f.respond(t, f.admin, request, "reject").RespondToRequest.Request.State)
		}
		available := membershipDecisionEvents(t, f, support, org, request)
		for _, event := range step.events {
			require.NotContains(t, available, event)
			answer := f.do(t, support, respondMutation, map[string]any{"id": request, "event": event})
			require.Equal(t, "FORBIDDEN", answer.code(t))
		}
		var state string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT state FROM membership_request WHERE id=$1`, request).Scan(&state))
		require.Equal(t, step.state, state)
	}
	otherRequest := submitMembershipApplication(t, f, other, org)
	require.Contains(t, membershipDecisionEvents(t, f, support, org, otherRequest), "approve")
	require.Equal(t, "APPROVED", f.respond(t, support, otherRequest, "approve").RespondToRequest.Request.State)
}

func TestSupportCannotCancelOwnOrganizationInvitation(t *testing.T) {
	f := newInviteFixture(t)
	org := inviteOrganization(t, f.pool, f.admin, "Organization invitations")
	support, _ := inviteUser(t, f.pool, "Support invitee")
	f.grant(t, support, entity.PlatformID, "support")

	for _, action := range []struct{ event, state string }{{"reject", "REJECTED"}, {"accept", "ACCEPTED"}} {
		answer := f.do(t, f.admin, inviteMutation, map[string]any{
			"resource": org, "input": map[string]any{"actors": []uuid.UUID{support}},
		})
		require.Empty(t, answer.Errors)
		var sent struct{ Invite []inviteOutcome }
		require.NoError(t, json.Unmarshal(answer.Data, &sent))
		require.Len(t, sent.Invite, 1)
		require.Equal(t, "SENT", sent.Invite[0].Outcome)
		request := sent.Invite[0].Request.ID

		available := membershipDecisionEvents(t, f, support, org, request)
		require.NotContains(t, available, "cancel")
		require.Contains(t, available, action.event)
		refused := f.do(t, support, respondMutation, map[string]any{"id": request, "event": "cancel"})
		require.Equal(t, "FORBIDDEN", refused.code(t))
		result := f.respond(t, support, request, action.event).RespondToRequest.Request
		require.Equal(t, action.state, result.State)
		if action.event == "reject" {
			require.Contains(t, result.AvailableEvents, "archive")
			require.Equal(t, "ARCHIVED", f.respond(t, support, request, "archive").RespondToRequest.Request.State)
		}
	}
}

func TestOptedInSpaceSupportCanApproveOwnApplication(t *testing.T) {
	f := newInviteFixture(t)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","allow_platform_support_as_admin":true}`)
	support, _ := inviteUser(t, f.pool, "Space Support applicant")
	f.grant(t, support, entity.PlatformID, "support")

	request := submitMembershipApplication(t, f, support, f.space)
	require.Contains(t, membershipDecisionEvents(t, f, support, f.space, request), "approve")
	require.Equal(t, "APPROVED", f.respond(t, support, request, "approve").RespondToRequest.Request.State)
}

func submitMembershipApplication(t *testing.T, f *inviteFixture, actor, resource uuid.UUID) uuid.UUID {
	t.Helper()
	const apply = `mutation($actor:UUID!,$target:UUID!){apply(actor:$actor,target:$target,answers:[]){request{id}}}`
	answer := f.do(t, actor, apply, map[string]any{"actor": actor, "target": resource})
	require.Empty(t, answer.Errors)
	return pendingOutcomeRequest(t, f, actor, resource)
}

func membershipDecisionEvents(t *testing.T, f *inviteFixture, actor, resource, request uuid.UUID) []string {
	t.Helper()
	const query = `query($resource:UUID!){requests(resource:$resource){edges{node{id availableEvents}}}}`
	answer := f.do(t, actor, query, map[string]any{"resource": resource})
	require.Empty(t, answer.Errors)
	var data struct {
		Requests model.MembershipRequestConnection
	}
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	for _, edge := range data.Requests.Edges {
		if edge.Node.ID == request {
			return edge.Node.AvailableEvents
		}
	}
	t.Fatalf("request %s is missing from the response", request)
	return nil
}
