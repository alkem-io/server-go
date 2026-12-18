package graphql_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestInvitationOutcomeExcludesTheAnsweringAdmin(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	enableIssuedNotificationGraph(t, f, nil)
	invitee, _ := inviteUser(t, f.pool, "Invited admin")
	ctx, pump := issuedNoticePump(t, f, "membership.decided.v1", joinedNoticeFact)

	invitation := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{invitee}, "roles": []string{"admin"}})
	require.Equal(t, "SENT", invitation[0].Outcome)
	accepted := f.respond(t, invitee, invitation[0].Request.ID, "accept")
	require.Equal(t, "ACCEPTED", accepted.RespondToRequest.Request.State)
	require.Contains(t, f.roles(t, invitee), "admin")

	outcome := pump("membership.decided.v1", f.space, 0)
	assertIssuedNotice(t, ctx, f, outcome, "space_admin_community_invitation_response", f.admin,
		"Invited admin accepted the invitation to Invite space", "accepted the invitation to join")
	var ownCopies int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM notification WHERE outbox_id=$1 AND recipient_id=$2) +
		(SELECT count(*) FROM notification_delivery WHERE outbox_id=$1 AND recipient_id=$2)`,
		outcome, invitee).Scan(&ownCopies))
	require.Zero(t, ownCopies)
	joined := pump(joinedNoticeFact, f.space, 0)
	assertIssuedNotice(t, ctx, f, joined, "user_membership_space_community_joined", invitee,
		"Invite space - Welcome to the Community!")
}

func TestSubspaceInvitationAnnouncesTheAncestorJoin(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	enableIssuedNotificationGraph(t, f, nil)
	subspace := f.subspace(t)
	subAdmin, _ := inviteUser(t, f.pool, "Subspace admin")
	invitee, _ := inviteUser(t, f.pool, "Subspace invitee")
	f.grant(t, subAdmin, f.space, "member")
	f.grant(t, subAdmin, subspace, "member", "admin")
	ctx, pump := issuedNoticePump(t, f, "membership.decided.v1", joinedNoticeFact)

	answer := f.do(t, f.admin, inviteMutation, map[string]any{
		"resource": subspace, "input": map[string]any{"actors": []uuid.UUID{invitee}},
	})
	require.Empty(t, answer.Errors)
	var sent struct{ Invite []inviteOutcome }
	require.NoError(t, json.Unmarshal(answer.Data, &sent))
	require.Equal(t, "SENT", sent.Invite[0].Outcome)
	require.Equal(t, "ACCEPTED", f.respond(t, invitee, sent.Invite[0].Request.ID, "accept").RespondToRequest.Request.State)

	ancestor := pump(joinedNoticeFact, f.space, 0)
	var joinRecipients []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT recipient_id FROM notification_delivery
		WHERE outbox_id=$1 AND purpose='member_joined' AND channel='email')`, ancestor).Scan(&joinRecipients))
	require.Equal(t, []uuid.UUID{f.admin}, joinRecipients)
	subJoined := pump(joinedNoticeFact, subspace, 0)
	subOutcome := pump("membership.decided.v1", subspace, 0)
	var notices []string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT purpose FROM notification_delivery
		WHERE outbox_id IN ($1,$2) AND recipient_id=$3 AND channel='email')`, subJoined, subOutcome, subAdmin).Scan(&notices))
	require.Equal(t, []string{"space_admin_community_invitation_response"}, notices)
}
