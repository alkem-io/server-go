package graphql_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

type membershipAuditEntry struct {
	Category, Action, Outcome, Role, Resource string
	Subject, Initiator, Effective             *uuid.UUID
}

// Platform Support's invitations into an organisation, their answers and the answers to applications are in the trail
// under platform_support, correlated by the request; the acceptance of a Support invitation is credited to Support
// while the accepting actor remains the effective actor. Organization admins and space requests leave no entry.
func TestSupportOrganizationMembershipIsAudited(t *testing.T) {
	f := newInviteFixture(t)
	support, _ := inviteUser(t, f.pool, "Support User")
	orgAdmin, _ := inviteUser(t, f.pool, "Org Admin")
	org := inviteOrganization(t, f.pool, orgAdmin, "Audited org")
	f.grant(t, support, entity.PlatformID, "support")
	inviteToOrg := func(t *testing.T, inviter uuid.UUID, input map[string]any) uuid.UUID {
		t.Helper()
		answer := f.do(t, inviter, inviteMutation, map[string]any{"resource": org, "input": input})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var sent struct{ Invite []inviteOutcome }
		require.NoError(t, json.Unmarshal(answer.Data, &sent))
		require.Equal(t, "SENT", sent.Invite[0].Outcome)
		return sent.Invite[0].Request.ID
	}
	correlated := func(t *testing.T, request uuid.UUID) []membershipAuditEntry {
		t.Helper()
		rows, err := f.pool.Query(t.Context(), `SELECT category,action,outcome,COALESCE(initiator_role,''),COALESCE(payload->>'resource',''),
		 subject_id,initiator_id,effective_actor_id FROM audit_entry WHERE correlation_id=$1 ORDER BY created_at,id`, request)
		require.NoError(t, err)
		defer rows.Close()
		entries := []membershipAuditEntry{}
		for rows.Next() {
			var e membershipAuditEntry
			require.NoError(t, rows.Scan(&e.Category, &e.Action, &e.Outcome, &e.Role, &e.Resource, &e.Subject, &e.Initiator, &e.Effective))
			entries = append(entries, e)
		}
		require.NoError(t, rows.Err())
		return entries
	}
	requireSupportEntry := func(t *testing.T, entry membershipAuditEntry, action string, subject uuid.UUID) {
		t.Helper()
		require.Equal(t, []any{"organization_administration", action, "committed", "platform_support", org.String()},
			[]any{entry.Category, entry.Action, entry.Outcome, entry.Role, entry.Resource})
		require.Equal(t, &subject, entry.Subject)
		require.Equal(t, &support, entry.Initiator)
	}
	application := func(t *testing.T, applicant uuid.UUID) uuid.UUID {
		t.Helper()
		id := uuid.Must(uuid.NewV7())
		_, err := f.pool.Exec(t.Context(), `SELECT create_membership_request($1,$2,'membership_application',$3,NULL,ARRAY['associate']::public.authz_credential_role[],
		 NULL,'[]'::jsonb,NULL,$3,now(),NULL,NULL)`, id, org, applicant)
		require.NoError(t, err)
		return id
	}

	t.Run("invite_and_accept", func(t *testing.T) {
		invitee, _ := inviteUser(t, f.pool, "Invited By Support")
		request := inviteToOrg(t, support, map[string]any{"actors": []uuid.UUID{invitee}})
		require.Equal(t, "ACCEPTED", f.respond(t, invitee, request, "accept").RespondToRequest.Request.State)
		entries := correlated(t, request)
		require.Len(t, entries, 2)
		requireSupportEntry(t, entries[0], "send_membership_invitation", invitee)
		require.Equal(t, &support, entries[0].Effective)
		requireSupportEntry(t, entries[1], "accept_membership_invitation", invitee)
		require.Equal(t, &invitee, entries[1].Effective)
		var setRoles int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_entry WHERE subject_id=$1 AND action='set_roles'`, invitee).Scan(&setRoles))
		require.Zero(t, setRoles)
	})
	t.Run("revoke", func(t *testing.T) {
		invitee, _ := inviteUser(t, f.pool, "Revoked By Support")
		request := inviteToOrg(t, support, map[string]any{"actors": []uuid.UUID{invitee}})
		require.Equal(t, "CANCELLED", f.respond(t, support, request, "cancel").RespondToRequest.Request.State)
		entries := correlated(t, request)
		require.Len(t, entries, 2)
		requireSupportEntry(t, entries[1], "cancel_membership_invitation", invitee)
	})
	t.Run("approve_application", func(t *testing.T) {
		applicant, _ := inviteUser(t, f.pool, "Approved Applicant")
		request := application(t, applicant)
		require.Equal(t, "APPROVED", f.respond(t, support, request, "approve").RespondToRequest.Request.State)
		entries := correlated(t, request)
		require.Len(t, entries, 1)
		requireSupportEntry(t, entries[0], "approve_membership_application", applicant)
		var settled string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT payload->>'state' FROM audit_entry WHERE correlation_id=$1`, request).Scan(&settled))
		require.Equal(t, "approved", settled, "the audit names the state the request was left in, not the step before it")
	})
	t.Run("reject_application", func(t *testing.T) {
		applicant, _ := inviteUser(t, f.pool, "Rejected Applicant")
		request := application(t, applicant)
		require.Equal(t, "REJECTED", f.respond(t, support, request, "reject").RespondToRequest.Request.State)
		entries := correlated(t, request)
		require.Len(t, entries, 1)
		requireSupportEntry(t, entries[0], "reject_membership_application", applicant)
	})
	const resend = `mutation($id:UUID!){resendInvitation(id:$id){id}}`
	t.Run("support_email_invitation", func(t *testing.T) {
		email := uuid.NewString() + "@example.test"
		request := inviteToOrg(t, support, map[string]any{"emails": []string{email}})
		require.Empty(t, f.do(t, support, resend, map[string]any{"id": request}).Errors)
		require.Equal(t, "CANCELLED", f.respond(t, support, request, "cancel").RespondToRequest.Request.State)
		entries := correlated(t, request)
		require.Len(t, entries, 3)
		for i, action := range []string{"send_platform_invitation", "resend_platform_invitation", "cancel_platform_invitation"} {
			entry := entries[i]
			require.Equal(t, membershipAuditEntry{Category: "organization_administration", Action: action,
				Outcome: "committed", Role: "platform_support", Resource: org.String(), Initiator: &support, Effective: &support}, entry)
		}
		var exposesEmail bool
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM audit_entry
 WHERE correlation_id=$1 AND strpos(payload::text,$2)>0)`, request, email).Scan(&exposesEmail))
		require.False(t, exposesEmail)
	})
	t.Run("claim_and_accept_audited_email_invitation", func(t *testing.T) {
		email := uuid.NewString() + "@example.test"
		source := inviteToOrg(t, support, map[string]any{"emails": []string{email}})
		invitee, _ := inviteUser(t, f.pool, "Claimed Invitee")
		_, err := f.pool.Exec(t.Context(), `UPDATE "user" SET email=$2,email_verified=true WHERE id=$1`, invitee, email)
		require.NoError(t, err)
		claim := consumers.Core(t.Context(), t, f.store)[app.InvitationClaimHandlerName]
		require.NoError(t, claim.Handle(t.Context(), app.OutboxMessage{Kind: "identity.email_verified.v1", AggregateID: invitee, Payload: firstVerification}))

		var addressed uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT r.id FROM membership_request r JOIN entity e USING(id)
 WHERE e.parent_id=$1 AND r.actor_id=$2 AND r.kind='membership_invitation'`, org, invitee).Scan(&addressed))
		require.NotEqual(t, source, addressed)
		require.Equal(t, "ACCEPTED", f.respond(t, invitee, addressed, "accept").RespondToRequest.Request.State)
		require.Len(t, correlated(t, source), 1)
		entries := correlated(t, addressed)
		require.Len(t, entries, 2)
		requireSupportEntry(t, entries[0], "claim_membership_invitation", invitee)
		requireSupportEntry(t, entries[1], "accept_membership_invitation", invitee)
		require.Equal(t, &invitee, entries[1].Effective)
	})
	t.Run("organization_admin_email_writes_nothing", func(t *testing.T) {
		request := inviteToOrg(t, orgAdmin, map[string]any{"emails": []string{uuid.NewString() + "@example.test"}})
		require.Empty(t, f.do(t, orgAdmin, resend, map[string]any{"id": request}).Errors)
		require.Empty(t, correlated(t, request))
	})
	t.Run("organization_admin_writes_nothing", func(t *testing.T) {
		invitee, _ := inviteUser(t, f.pool, "Invited By Admin")
		request := inviteToOrg(t, orgAdmin, map[string]any{"actors": []uuid.UUID{invitee}})
		require.Equal(t, "ACCEPTED", f.respond(t, invitee, request, "accept").RespondToRequest.Request.State)
		require.Empty(t, correlated(t, request))
	})
	t.Run("space_invitation_writes_nothing", func(t *testing.T) {
		invitee, _ := inviteUser(t, f.pool, "Space Invitee")
		request := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{invitee}})[0].Request.ID
		require.Equal(t, "ACCEPTED", f.respond(t, invitee, request, "accept").RespondToRequest.Request.State)
		require.Empty(t, correlated(t, request))
	})
	t.Run("offerer_deleted_writes_nothing", func(t *testing.T) {
		invitee, _ := inviteUser(t, f.pool, "Orphaned Invitee")
		request := inviteToOrg(t, support, map[string]any{"actors": []uuid.UUID{invitee}})
		_, err := f.pool.Exec(t.Context(), `UPDATE audit_entry SET initiator_id=NULL WHERE correlation_id=$1`, request)
		require.NoError(t, err)
		require.Equal(t, "ACCEPTED", f.respond(t, invitee, request, "accept").RespondToRequest.Request.State)
		entries := correlated(t, request)
		require.Len(t, entries, 1)
		require.Equal(t, "send_membership_invitation", entries[0].Action)
	})
}
