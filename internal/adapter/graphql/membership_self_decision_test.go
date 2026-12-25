package graphql_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestSupportCannotInviteItselfIntoOrganization(t *testing.T) {
	f := newInviteFixture(t)
	org := inviteOrganization(t, f.pool, f.admin, "Organization invitations")
	support, _ := inviteUser(t, f.pool, "Support inviter")
	other, _ := inviteUser(t, f.pool, "Other invitee")
	f.grant(t, support, entity.PlatformID, "support")
	var supportEmail string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT email FROM "user" WHERE id=$1`, support).Scan(&supportEmail))

	invite := func(actor uuid.UUID, input map[string]any) gqlAnswer {
		return f.do(t, actor, inviteMutation, map[string]any{"resource": org, "input": input})
	}
	for _, input := range []map[string]any{
		{"actors": []uuid.UUID{support}},
		{"emails": []string{supportEmail}},
		{"actors": []uuid.UUID{other, support}, "emails": []string{"new@example.test"}},
	} {
		require.Equal(t, "FORBIDDEN", invite(support, input).code(t))
		var count int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM membership_request r
		 JOIN entity e USING(id) WHERE e.parent_id=$1`, org).Scan(&count))
		require.Zero(t, count)
	}

	outcomes := func(answer gqlAnswer) []inviteOutcome {
		t.Helper()
		require.Empty(t, answer.Errors)
		var result struct{ Invite []inviteOutcome }
		require.NoError(t, json.Unmarshal(answer.Data, &result))
		require.Len(t, result.Invite, 2)
		return result.Invite
	}
	sent := outcomes(invite(support, map[string]any{"actors": []uuid.UUID{other}, "emails": []string{"new@example.test"}}))
	require.Equal(t, "SENT", sent[0].Outcome)
	require.Equal(t, "SENT", sent[1].Outcome)

	adminInvitee, _ := inviteUser(t, f.pool, "Admin invitee")
	sent = outcomes(invite(f.admin, map[string]any{"actors": []uuid.UUID{f.admin, adminInvitee}}))
	require.Equal(t, "ALREADY_MEMBER", sent[0].Outcome)
	require.Equal(t, "SENT", sent[1].Outcome)
}

func TestOrganizationSelfInvitationUsesAssignUnderDelegation(t *testing.T) {
	f := newInviteFixture(t)
	org := inviteOrganization(t, f.pool, f.admin, "Delegated invitations")
	requester, _ := inviteUser(t, f.pool, "Delegated requester")
	acting := app.ActorContext{Requester: requester, Effective: f.admin}
	const mutation = `mutation($resource:UUID!,$input:InviteInput!){invite(resource:$resource,input:$input){outcome}}`
	invite := func(input map[string]any) gqlAnswer {
		return f.doAs(t, acting, mutation,
			map[string]any{"resource": org, "input": input})
	}
	self := map[string]any{"actors": []uuid.UUID{f.admin}}
	grantMembershipActAs(t, f, acting, false, "READ", "INVITE")
	require.Equal(t, "FORBIDDEN", invite(self).code(t))
	grantMembershipActAs(t, f, acting, false, "READ", "ASSIGN")
	for _, input := range []map[string]any{
		{"actors": []uuid.UUID{f.admin, requester}},
		{"actors": []uuid.UUID{f.admin}, "emails": []string{"new@example.test"}},
	} {
		require.Equal(t, "FORBIDDEN", invite(input).code(t))
	}
	var count int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM membership_request r
	 JOIN entity e USING(id) WHERE e.parent_id=$1`, org).Scan(&count))
	require.Zero(t, count)
	answer := invite(self)
	require.Empty(t, answer.Errors)
	require.JSONEq(t, `{"invite":[{"outcome":"ALREADY_MEMBER"}]}`, string(answer.Data))
}

func TestDelegatedSupportTargetsTheEffectiveActor(t *testing.T) {
	f := newInviteFixture(t)
	requester, _ := inviteUser(t, f.pool, "Support delegate")
	support, _ := inviteUser(t, f.pool, "Effective Support actor")
	f.grant(t, support, entity.PlatformID, "support")
	acting := app.ActorContext{Requester: requester, Effective: support}
	grantMembershipActAs(t, f, acting, false, "READ", "INVITE", "GRANT")

	t.Run("invitation", func(t *testing.T) {
		org := inviteOrganization(t, f.pool, f.admin, "Delegated support invitations")
		const mutation = `mutation($resource:UUID!,$input:InviteInput!){invite(resource:$resource,input:$input){outcome}}`
		invite := func(target uuid.UUID) gqlAnswer {
			return f.doAs(t, acting, mutation, map[string]any{"resource": org, "input": map[string]any{"actors": []uuid.UUID{target}}})
		}
		require.Equal(t, "FORBIDDEN", invite(support).code(t))
		answer := invite(requester)
		require.Empty(t, answer.Errors)
		require.JSONEq(t, `{"invite":[{"outcome":"SENT"}]}`, string(answer.Data))
	})
	t.Run("application", func(t *testing.T) {
		org := inviteOrganization(t, f.pool, f.admin, "Delegated support applications")
		ownRequest := submitMembershipApplication(t, f, support, org)
		requesterRequest := submitMembershipApplication(t, f, requester, org)
		const mutation = `mutation($id:UUID!){respondToRequest(id:$id,event:"approve"){request{state}}}`
		approve := func(id uuid.UUID) gqlAnswer {
			return f.doAs(t, acting, mutation, map[string]any{"id": id})
		}
		require.Equal(t, "FORBIDDEN", approve(ownRequest).code(t))
		require.Equal(t, ownRequest, pendingOutcomeRequest(t, f, support, org))
		answer := approve(requesterRequest)
		require.Empty(t, answer.Errors)
		require.JSONEq(t, `{"respondToRequest":{"request":{"state":"APPROVED"}}}`, string(answer.Data))
	})
}

func grantMembershipActAs(t *testing.T, f *inviteFixture, actor app.ActorContext, revealPerformer bool, privileges ...string) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,value,authz_delegation_mask)
	 SELECT $1,$2,id,'{}',ROW(false,$3::text[]::authz_privilege[],NULL::uuid[],$4::boolean)::authz_delegation_mask
	 FROM attribute_type WHERE namespace='core' AND name='delegation_grant'
	 ON CONFLICT (entity_id,actor_id,attribute_type_id,state_key) DO UPDATE SET authz_delegation_mask=excluded.authz_delegation_mask`,
		actor.Requester, actor.Effective, privileges, revealPerformer)
	require.NoError(t, err)
}

func TestEmailInvitationClaimUsesEffectiveOrganizationIssuer(t *testing.T) {
	f := newInviteFixture(t)
	support, _ := inviteUser(t, f.pool, "Support issuer")
	delegate, _ := inviteUser(t, f.pool, "Delegated issuer")
	f.grant(t, support, entity.PlatformID, "support")
	membershipSpaceFacts(t, f, f.space, `{"allow_platform_support_as_admin":true}`)
	direct := app.WithActor(t.Context(), app.ActorContext{Requester: support, Effective: support})
	requester := app.WithActor(t.Context(), app.ActorContext{Requester: delegate, Effective: delegate})
	grantMembershipActAs(t, f, app.ActorContext{Requester: delegate, Effective: support}, true, "READ", "INVITE")
	identity, err := app.ResolveActingIdentity(requester, f.store, &support)
	require.NoError(t, err)
	delegated, err := app.ActAs(requester, identity)
	require.NoError(t, err)
	require.Equal(t, delegate, app.AttributedActor(delegated))
	require.Equal(t, support, app.VerdictActor(delegated))
	consumer := consumers.Core(t.Context(), t, f.store)[app.InvitationClaimHandlerName]

	for _, tc := range []struct {
		name                string
		claimant            uuid.UUID
		delegated, space    bool
		wantAddressedCopies int
	}{
		{name: "organization issuer", claimant: support},
		{name: "another account", wantAddressedCopies: 1},
		{name: "delegated requester", claimant: delegate, delegated: true, wantAddressedCopies: 1},
		{name: "delegated effective issuer", claimant: support, delegated: true},
		{name: "Space issuer", claimant: support, space: true, wantAddressedCopies: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource, ctx := f.space, direct
			if !tc.space {
				resource = inviteOrganization(t, f.pool, f.admin, "Email invitations")
			}
			if tc.delegated {
				ctx = delegated
			}
			email := uuid.NewString() + "@example.test"
			const mutation = `mutation($resource:UUID!,$input:InviteInput!){invite(resource:$resource,input:$input){outcome request{id}}}`
			answer := f.doWithContext(t, ctx, mutation, map[string]any{"resource": resource, "input": map[string]any{"emails": []string{email}}})
			require.Empty(t, answer.Errors)
			var sent struct{ Invite []inviteOutcome }
			require.NoError(t, json.Unmarshal(answer.Data, &sent))
			require.Len(t, sent.Invite, 1)
			require.Equal(t, "SENT", sent.Invite[0].Outcome)
			require.NotNil(t, sent.Invite[0].Request)
			source := sent.Invite[0].Request.ID

			claimant := tc.claimant
			if claimant == uuid.Nil {
				claimant, _ = inviteUser(t, f.pool, "New claimant")
			}
			_, err := f.pool.Exec(t.Context(), `UPDATE "user" SET email=$2,email_verified=true WHERE id=$1`, claimant, email)
			require.NoError(t, err)
			require.NoError(t, consumer.Handle(t.Context(), app.OutboxMessage{Kind: "identity.email_verified.v1", AggregateID: claimant, Payload: firstVerification}))

			var archived bool
			var issuer uuid.UUID
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT r.state='archived' AND r.profile_created AND r.actor_id IS NULL, e.created_by
			 FROM membership_request r JOIN entity e USING(id) WHERE r.id=$1`, source).Scan(&archived, &issuer))
			require.True(t, archived)
			require.Equal(t, support, issuer)
			var addressed, roles int
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT
			 (SELECT count(*) FROM membership_request r JOIN entity e USING(id)
			  WHERE e.parent_id=$1 AND r.actor_id=$2 AND r.kind='membership_invitation'),
			 (SELECT count(*) FROM credential WHERE resource_id=$1 AND actor_id=$2)`, resource, claimant).Scan(&addressed, &roles))
			require.Equal(t, tc.wantAddressedCopies, addressed)
			if tc.wantAddressedCopies == 0 {
				require.Zero(t, roles)
			}
		})
	}
}

func TestOrganizationInvitePickerSkipsSupportItselfBeforePaging(t *testing.T) {
	f := newInviteFixture(t)
	org := inviteOrganization(t, f.pool, f.admin, "Picker invitations")
	support, _ := inviteUser(t, f.pool, "Picker A Support")
	other, _ := inviteUser(t, f.pool, "Picker B Other")
	more, _ := inviteUser(t, f.pool, "Picker C Other")
	f.grant(t, support, entity.PlatformID, "support")
	acting := app.ActorContext{Requester: other, Effective: support}
	grantMembershipActAs(t, f, acting, false, "READ", "READ_META", "INVITE")

	const picker = `query($org:UUID!,$after:String){candidates(resource:$org,role:"associate",entry:INVITE,terms:"Picker",first:1,after:$after){
	 edges{node{id}} pageInfo{hasNextPage endCursor}}}`
	var after *string
	for i, expected := range []uuid.UUID{other, more} {
		answer := f.doAs(t, acting, picker, map[string]any{"org": org, "after": after})
		require.Empty(t, answer.Errors)
		var page struct {
			Candidates struct {
				Edges    []struct{ Node struct{ ID uuid.UUID } }
				PageInfo model.PageInfo
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &page))
		require.Len(t, page.Candidates.Edges, 1)
		require.Equal(t, expected, page.Candidates.Edges[0].Node.ID)
		require.Equal(t, i == 0, page.Candidates.PageInfo.HasNextPage)
		after = page.Candidates.PageInfo.EndCursor
	}
}

func TestSupportCannotApproveOwnOrganizationApplication(t *testing.T) {
	f := newInviteFixture(t)
	org := inviteOrganization(t, f.pool, f.admin, "Organization applications")
	support, _ := inviteUser(t, f.pool, "Support applicant")
	other, _ := inviteUser(t, f.pool, "Other applicant")
	f.grant(t, support, entity.PlatformID, "support")

	request := submitMembershipApplication(t, f, support, org)
	refusesApprove := func() {
		require.NotContains(t, membershipDecisionEvents(t, f, support, org, request), "approve")
		require.Equal(t, "FORBIDDEN", f.do(t, support, respondMutation, map[string]any{"id": request, "event": "approve"}).code(t))
	}
	refusesApprove()
	for _, step := range []struct{ event, state string }{{"reject", "REJECTED"}, {"reopen", "NEW"}, {"reject", "REJECTED"}, {"archive", "ARCHIVED"}} {
		require.Contains(t, membershipDecisionEvents(t, f, support, org, request), step.event)
		require.Equal(t, step.state, f.respond(t, support, request, step.event).RespondToRequest.Request.State)
		if step.state == "NEW" {
			refusesApprove()
		}
	}
	otherRequest := submitMembershipApplication(t, f, other, org)
	require.Contains(t, membershipDecisionEvents(t, f, support, org, otherRequest), "approve")
	require.Equal(t, "APPROVED", f.respond(t, support, otherRequest, "approve").RespondToRequest.Request.State)
}

// An applicant sees and takes the withdrawal of their own application to an organization as to a Space, through the
// client's pending applications (legacy application.service.authorization.ts:43-60, #198).
func TestApplicantWithdrawsOwnApplication(t *testing.T) {
	f := newInviteFixture(t)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications"}`)
	org := inviteOrganization(t, f.pool, f.admin, "Organization withdrawals")
	for i, resource := range []uuid.UUID{org, f.space} {
		applicant, _ := inviteUser(t, f.pool, fmt.Sprintf("Withdrawing applicant %d", i))
		request := submitMembershipApplication(t, f, applicant, resource)
		answer := f.do(t, applicant, clientPendingMemberships, nil)
		require.Empty(t, answer.Errors)
		var data struct {
			Viewer struct {
				PendingApplications []struct{ AvailableEvents []string }
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		require.Len(t, data.Viewer.PendingApplications, 1)
		require.Contains(t, data.Viewer.PendingApplications[0].AvailableEvents, "cancel")
		require.Equal(t, "CANCELLED", f.respond(t, applicant, request, "cancel").RespondToRequest.Request.State)
	}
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
