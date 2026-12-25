package graphql_test

import (
	"context"
	"encoding/json"
	"mime"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestIssuedMemberJoinedExcludesActingAdmin(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"ApproveApplication", "DirectAdd"} {
		t.Run(path, func(t *testing.T) {
			f := newInviteFixture(t)
			enableIssuedNotificationGraph(t, f, nil)
			member, _ := inviteUser(t, f.pool, "Joining member")
			observer, _ := inviteUser(t, f.pool, "Other admin")
			f.grant(t, observer, f.space, "member", "admin")
			ctx, pump := issuedNoticePump(t, f, joinedNoticeFact)

			scope := f.space
			if path == "DirectAdd" {
				scope = f.subspace(t)
				f.grant(t, member, f.space, "member")
				f.grant(t, observer, scope, "member", "admin")
				require.Empty(t, f.do(t, f.admin, setRolesMutation, map[string]any{
					"resource": scope, "actor": member, "roles": []string{"member"},
				}).Errors)
			} else {
				membershipSpaceFacts(t, f, scope, `{"membership_policy":"applications","parent_rights_policy":"inherit"}`)
				const apply = `mutation($actor:UUID!,$target:UUID!){apply(actor:$actor,target:$target,answers:[]){request{id}}}`
				require.Empty(t, f.do(t, member, apply, map[string]any{"actor": member, "target": scope}).Errors)
				request := pendingOutcomeRequest(t, f, member, scope)
				require.Equal(t, "APPROVED", f.respond(t, f.admin, request, "approve").RespondToRequest.Request.State)
			}
			event := pump(joinedNoticeFact, scope, 0)
			all := []string{"inapp", "email", "push"}
			for _, want := range []struct {
				recipient uuid.UUID
				purpose   string
				channels  []string
			}{
				{observer, "member_joined", all},
				{member, "user_membership_space_community_joined", all},
				{f.admin, "member_joined", nil},
			} {
				var channels []string
				require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(
 SELECT d.channel FROM notification_delivery d WHERE d.outbox_id=$1 AND d.recipient_id=$2 AND d.purpose=$3
 UNION ALL SELECT 'inapp' FROM notification n JOIN attribute_type a ON a.id=n.type_id
 WHERE n.outbox_id=$1 AND n.recipient_id=$2 AND a.name=$3)`, event, want.recipient, want.purpose).Scan(&channels))
				require.ElementsMatch(t, want.channels, channels, "%s for %s", want.purpose, want.recipient)
			}
		})
	}
}

func TestIssuedMembershipOutcomes(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	enableIssuedNotificationGraph(t, f, nil)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","parent_rights_policy":"inherit"}`)
	ctx, pump := issuedNoticePump(t, f, "membership.decided.v1", "member.joined.v1", "membership.requested.v1")
	alice, _ := inviteUser(t, f.pool, "Alice applicant")
	bob, _ := inviteUser(t, f.pool, "Bob member")
	nancy, _ := inviteUser(t, f.pool, "Nancy invitee")
	const apply = `mutation($actor:UUID!,$resource:UUID!){apply(actor:$actor,target:$resource,answers:[]){request{id}}}`
	require.Empty(t, f.do(t, alice, apply, map[string]any{"actor": alice, "resource": f.space}).Errors)
	application := pendingOutcomeRequest(t, f, alice, f.space)
	require.Equal(t, "REJECTED", f.respond(t, f.admin, application, "reject").RespondToRequest.Request.State)
	assertOutcomeRetriedAfterFaceReadFailure(t, ctx, f, "membership.decided.v1", f.space)
	declined := pump("membership.decided.v1", f.space, 0)
	assertIssuedNotice(t, ctx, f, declined, "user_membership_space_community_joined", alice,
		"Ada Admin declined your application for Invite space", "declined your application")
	assertApplicationOutcome(t, f, alice, new("declined"))

	require.Empty(t, f.do(t, bob, apply, map[string]any{"actor": bob, "resource": f.space}).Errors)
	application = pendingOutcomeRequest(t, f, bob, f.space)
	require.Equal(t, "APPROVED", f.respond(t, f.admin, application, "approve").RespondToRequest.Request.State)
	approved := pump("membership.decided.v1", f.space, declined)
	joined := pump("member.joined.v1", f.space, approved)
	var requestID uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (payload->>'request_id')::uuid FROM outbox WHERE id=$1`, joined).Scan(&requestID))
	require.Equal(t, application, requestID)
	assertIssuedNotice(t, ctx, f, joined, "user_membership_space_community_joined", bob,
		"Invite space - Welcome to the Community!", "Thank you for joining")
	assertApplicationOutcome(t, f, bob, new("accepted"))

	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"open"}`)
	plain, _ := inviteUser(t, f.pool, "Plain join")
	const join = `mutation($actor:UUID!,$space:UUID!){joinSpace(actor:$actor,space:$space){node{id}}}`
	require.Empty(t, f.do(t, plain, join, map[string]any{"actor": plain, "space": f.space}).Errors)
	plainJoin := pump("member.joined.v1", f.space, joined)
	assertApplicationOutcome(t, f, plain, nil)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications"}`)

	answer := f.do(t, f.admin, inviteMutation, map[string]any{"resource": f.space, "input": map[string]any{"actors": []uuid.UUID{nancy}}})
	require.Empty(t, answer.Errors)
	request := pendingOutcomeRequest(t, f, nancy, f.space)
	f.grant(t, nancy, f.space, "member")
	require.Equal(t, "ACCEPTED", f.respond(t, nancy, request, "accept").RespondToRequest.Request.State)
	accepted := pump("membership.decided.v1", f.space, plainJoin)
	assertIssuedNotice(t, ctx, f, accepted, "space_admin_community_invitation_response", f.admin,
		"Nancy invitee accepted the invitation to Invite space", "accepted the invitation to join")
	var count int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND id>$2 AND kind='member.joined.v1'`,
		f.space, plainJoin).Scan(&count))
	require.Zero(t, count)

	deferred, _ := inviteUser(t, f.pool, "Deferred invitee")
	holder, _ := inviteUser(t, f.pool, "Current lead")
	invitation := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{deferred}, "roles": []string{"lead"}})
	require.Equal(t, "SENT", invitation[0].Outcome)
	f.grant(t, holder, f.space, "member", "lead")
	decision := f.respond(t, deferred, invitation[0].Request.ID, "accept").RespondToRequest.Request
	require.Equal(t, "ACCEPTED", decision.State)
	require.Equal(t, []struct{ Role, Reason string }{{"lead", "ROLE_LIMITS"}}, decision.WithheldRoles)
	withheld := pump("membership.decided.v1", f.space, accepted)
	var storedRoles []kind.WithheldRole
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload->'withheld_roles' FROM outbox WHERE id=$1`, withheld).Scan(&storedRoles))
	require.Equal(t, []kind.WithheldRole{{Role: "lead", Reason: "role_limits"}}, storedRoles)
	assertIssuedNotice(t, ctx, f, withheld, "space_admin_community_invitation_response", f.admin,
		"Deferred invitee accepted the invitation to Invite space", "accepted the invitation to join")
	// the in-app notice names withheld roles on an organization only, as legacy (#392)
	var inApp string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload::text FROM notification WHERE outbox_id=$1 AND recipient_id=$2`, withheld, f.admin).Scan(&inApp))
	require.NotContains(t, inApp, "withheld_roles")
	require.Positive(t, deliverIssuedNotices(t, ctx, f)["space_admin_community_invitation_response:email"])

	expired, _ := inviteUser(t, f.pool, "Expired invitee")
	invitation = f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{expired}})
	require.Equal(t, "SENT", invitation[0].Outcome)
	_, err := f.pool.Exec(ctx, `UPDATE membership_request SET expires_at=now()-interval '1 second' WHERE id=$1`, invitation[0].Request.ID)
	require.NoError(t, err)
	expiredFact := pump("membership.requested.v1", f.space, withheld)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM notification WHERE outbox_id=$1) +
		(SELECT count(*) FROM notification_delivery WHERE outbox_id=$1)`, expiredFact).Scan(&count))
	require.Zero(t, count, "an invitation that expires before intake delivers no copies")
}

func assertApplicationOutcome(t *testing.T, f *inviteFixture, recipient uuid.UUID, want *string) {
	t.Helper()
	reply := f.do(t, recipient, `{notifications{edges{node{type payload}}}}`, nil)
	require.Empty(t, reply.Errors)
	var data struct {
		Notifications struct {
			Edges []struct {
				Node struct {
					Type    string
					Payload map[string]any
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(reply.Data, &data))
	for _, edge := range data.Notifications.Edges {
		if edge.Node.Type != "user_membership_space_community_joined" {
			continue
		}
		if want == nil {
			require.NotContains(t, edge.Node.Payload, "outcome")
		} else {
			require.Equal(t, *want, edge.Node.Payload["outcome"])
		}
		return
	}
	t.Fatal("space membership notification missing")
}

func TestIssuedOrganizationMembershipOutcomes(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	enableIssuedNotificationGraph(t, f, nil)
	admin, _ := inviteUser(t, f.pool, "Organization decision admin")
	org := inviteOrganization(t, f.pool, admin, "Decision organization")
	owner, _ := inviteUser(t, f.pool, "Organization decision owner")
	f.grant(t, owner, org, "associate", "owner")
	ctx, pump := issuedNoticePump(t, f, "membership.decided.v1")
	var last int64
	for _, decision := range []struct{ action, state, copy string }{
		{"approve", "APPROVED", "approved"},
		{"reject", "REJECTED", "declined"},
	} {
		actor, _ := inviteUser(t, f.pool, "Associate applicant "+decision.copy)
		const apply = `mutation($actor:UUID!,$resource:UUID!){apply(actor:$actor,target:$resource,answers:[]){request{id}}}`
		require.Empty(t, f.do(t, actor, apply, map[string]any{"actor": actor, "resource": org}).Errors)
		request := pendingOutcomeRequest(t, f, actor, org)
		require.Equal(t, decision.state, f.respond(t, admin, request, decision.action).RespondToRequest.Request.State)
		last = pump("membership.decided.v1", org, last)
		assertIssuedNotice(t, ctx, f, last, "user_membership_organization_associate_application_decided", actor,
			"Your application to associate with Decision organization was "+decision.copy, "was "+decision.copy)
	}
	const inbox = `{notifications(first:50){edges{node{type payload}}}}`
	for _, decision := range []struct{ action, state, copy string }{
		{"accept", "ACCEPTED", "accepted"},
		{"reject", "REJECTED", "declined"},
	} {
		name := "Associate invitee " + decision.copy
		actor, _ := inviteUser(t, f.pool, name)
		answer := f.do(t, admin, inviteMutation, map[string]any{"resource": org, "input": map[string]any{"actors": []uuid.UUID{actor}}})
		require.Empty(t, answer.Errors)
		request := pendingOutcomeRequest(t, f, actor, org)
		require.Equal(t, decision.state, f.respond(t, actor, request, decision.action).RespondToRequest.Request.State)
		last = pump("membership.decided.v1", org, last)
		assertIssuedNotice(t, ctx, f, last, "organization_admin_associate_invitation_response", admin,
			name+" "+decision.copy+" the invitation to associate with Decision organization", "the invitation to associate")
		answer = f.do(t, admin, inbox, nil)
		require.Empty(t, answer.Errors)
		require.Contains(t, string(answer.Data), `"outcome":"`+decision.copy+`"`)
		require.NotContains(t, string(answer.Data), "withheld_roles", "every offered role was given")
		applicantInbox := f.do(t, actor, inbox, nil)
		require.Empty(t, applicantInbox.Errors)
		require.NotContains(t, string(applicantInbox.Data), `"outcome"`)
	}
	// An offered role that could not be given is named in the admins' in-app notice, as in their e-mail (#392).
	invitee, _ := inviteUser(t, f.pool, "Owner invitee")
	answer := f.do(t, admin, inviteMutation, map[string]any{"resource": org, "input": map[string]any{
		"actors": []uuid.UUID{invitee}, "roles": []string{"owner"}}})
	require.Empty(t, answer.Errors)
	request := pendingOutcomeRequest(t, f, invitee, org)
	for _, name := range []string{"Second decision owner", "Third decision owner"} {
		holder, _ := inviteUser(t, f.pool, name)
		f.grant(t, holder, org, "associate", "owner")
	}
	accepted := f.respond(t, invitee, request, "accept").RespondToRequest.Request
	require.Equal(t, []struct{ Role, Reason string }{{"owner", "ROLE_LIMITS"}}, accepted.WithheldRoles)
	last = pump("membership.decided.v1", org, last)
	assertIssuedNotice(t, ctx, f, last, "organization_admin_associate_invitation_response", admin,
		"Owner invitee accepted the invitation to associate with Decision organization", "The Owner role could not be granted.")
	answer = f.do(t, admin, inbox, nil)
	require.Empty(t, answer.Errors)
	require.Contains(t, string(answer.Data), `"withheld_roles":["owner"]`)
	require.Positive(t, deliverIssuedNotices(t, ctx, f)["organization_admin_associate_invitation_response:email"])
	// The invitation response stays with admins: an owner who is not an admin is not told (#394).
	var owned int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM notification WHERE recipient_id=$1)+
		(SELECT count(*) FROM notification_delivery WHERE recipient_id=$1)`, owner).Scan(&owned))
	require.Zero(t, owned)
}

func pendingOutcomeRequest(t *testing.T, f *inviteFixture, actor, resource uuid.UUID) uuid.UUID {
	t.Helper()
	var request uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT r.id FROM membership_request r JOIN entity e ON e.id=r.id
		WHERE r.actor_id=$1 AND e.parent_id=$2 AND r.state IN ('new','invited')`, actor, resource).Scan(&request))
	return request
}

func TestIssuedPlatformRoleNotifications(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	operator, _ := inviteUser(t, f.pool, "Roles observer")
	target, _ := inviteUser(t, f.pool, "Role recipient")
	for _, actor := range []uuid.UUID{operator, f.admin} {
		f.grant(t, actor, entity.PlatformID, "roles-admin")
	}
	f.grant(t, f.admin, entity.PlatformID, "users-admin")
	// both roles-admins turn on every channel of the notice, so the acting admin's missing push is the exclusion's
	_, err := f.pool.Exec(t.Context(), `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
		SELECT u.id,t.id,true,true,true FROM unnest(ARRAY[$1::uuid,$2::uuid]) u(id)
		CROSS JOIN attribute_type t WHERE t.namespace='core' AND t.name='platform_admin_user_global_role_changed'`, operator, f.admin)
	require.NoError(t, err)
	read := &app.SubtreeService{Repository: f.store, Faces: f.store, Accounts: f.store}
	svc := &app.Services{MembershipRoles: &app.MembershipRoleService{Tx: f.store, Reader: f.store},
		ActorLifecycle: &app.ActorLifecycle{Repository: f.store},
		Boot:           &app.BootService{Reader: read, Repository: f.store, Domain: "platform.test"},
		Viewer:         &app.ViewerService{Reader: f.store, Accounts: f.store},
		Guard:          &app.AuthzGuard{Access: f.store.Credentials(), Logger: zap.NewNop()}}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: svc}, Directives: resolver.Directives(),
	}), false, false)
	ctx, pump := issuedNoticePump(t, f, "platform.role.changed.v1")
	const change = `mutation($actor:UUID!,$roles:[String!]!){setPlatformRoles(actor:$actor,roles:$roles){id}}`
	args := map[string]any{"actor": target, "roles": []string{"feature-virtual-assistant"}}
	require.Empty(t, f.do(t, f.admin, change, args).Errors)
	feature := pump("platform.role.changed.v1", target, 0)
	assertNoOutcomeCopies(t, ctx, f, feature)

	args["roles"] = []string{"support", "feature-virtual-assistant", "feature-organization-creator"}
	require.Empty(t, f.do(t, f.admin, change, args).Errors)
	assertOutcomeRetriedAfterFaceReadFailure(t, ctx, f, "platform.role.changed.v1", target)
	event := pump("platform.role.changed.v1", target, feature)
	rows := func(query string, params ...any) (n int) {
		require.NoError(t, f.pool.QueryRow(ctx, query, params...).Scan(&n))
		return n
	}
	// Every roles-admin is told, the admin who made the change included, in-app and by e-mail; only the others by push (#417).
	for _, recipient := range []uuid.UUID{operator, f.admin} {
		assertOutcomeEmail(t, ctx, f, event, "platform_admin_user_global_role_changed", recipient,
			"Global role change on Alkemio: Role recipient - added - Platform Support", "Action carried out by: Ada Admin.")
		require.Equal(t, 1, rows(`SELECT count(*) FROM notification WHERE outbox_id=$1 AND recipient_id=$2`, event, recipient))
	}
	pushes := `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1 AND recipient_id=$2 AND channel='push'`
	require.Equal(t, 1, rows(pushes, event, operator))
	require.Zero(t, rows(pushes, event, f.admin), "no push to the admin about their own change")
	require.Empty(t, f.do(t, f.admin, change, args).Errors)
	args["roles"] = []string{}
	require.Empty(t, f.do(t, f.admin, change, args).Errors)
	removed := pump("platform.role.changed.v1", target, event)
	for _, recipient := range []uuid.UUID{operator, f.admin} {
		assertOutcomeEmail(t, ctx, f, removed, "platform_admin_user_global_role_changed", recipient,
			"Global role change on Alkemio: Role recipient - removed - Platform Support", "removed - Platform Support")
	}
	require.Equal(t, 1, rows(pushes, removed, operator))
	require.Zero(t, rows(pushes, removed, f.admin))
	var count int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='platform.role.changed.v1'`, target).Scan(&count))
	require.Equal(t, 3, count)
	require.Positive(t, deliverIssuedNotices(t, ctx, f)["platform_admin_user_global_role_changed:email"])

	args["roles"] = []string{"support"}
	require.Empty(t, f.do(t, f.admin, change, args).Errors)
	const park = `mutation($id:UUID!){parkActor(id:$id,mode:KEPT){id mode}}`
	require.Empty(t, f.do(t, f.admin, park, map[string]any{"id": target}).Errors)
	parked := pump("platform.role.changed.v1", target, removed)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM notification WHERE outbox_id=$1) +
		(SELECT count(*) FROM notification_delivery WHERE outbox_id=$1)`, parked).Scan(&count))
	require.Zero(t, count)
}

func TestPostReactorIdentitiesUsePlatformReadUsers(t *testing.T) {
	t.Parallel()
	f := newOutcomePostFixture(t)
	member, _ := inviteUser(t, f.pool, "Reactor")
	f.grant(t, member, f.space, "member")
	post := createOutcomePost(t, f, f.admin, f.space, "text", "Reaction post", nil, true)
	const react = `mutation($id:UUID!){react(post:$id,emoji:"heart"){id}}`
	require.Empty(t, f.do(t, member, react, map[string]any{"id": post}).Errors)
	const reactions = `reactions{total reactors{emoji actor{id}}}`
	const read = `query($id:UUID!){post(id:$id){` + reactions + `}}`
	const node = `query($id:UUID!){node(id:$id){... on Post{` + reactions + `}}}`
	const subtree = `query($id:UUID!){subtree(root:$id,maxDepth:0,includeRoot:true){edges{node{... on Post{` + reactions + `}}}}}`
	face := `{"reactions":{"total":1,"reactors":[{"emoji":"heart","actor":{"id":"` + member.String() + `"}}]}}`
	for _, entry := range []struct{ query, want string }{
		{read, `{"post":` + face + `}`},
		{node, `{"node":` + face + `}`},
		{subtree, `{"subtree":{"edges":[{"node":` + face + `}]}}`},
	} {
		answer := f.do(t, f.admin, entry.query, map[string]any{"id": post})
		require.Empty(t, answer.Errors)
		require.JSONEq(t, entry.want, string(answer.Data))
	}
	answer := f.do(t, entity.AnonymousActorID, read, map[string]any{"id": post})
	require.Empty(t, answer.Errors)
	require.JSONEq(t, `{"post":{"reactions":{"total":1,"reactors":null}}}`, string(answer.Data))
}

func TestIssuedForumAndReactionNotifications(t *testing.T) {
	t.Parallel()
	f := newOutcomePostFixture(t)
	member, _ := inviteUser(t, f.pool, "Reaction member")
	f.grant(t, member, f.space, "member")
	f.grant(t, f.admin, entity.PlatformID, "support")
	setOutcomePreferences(t, f, f.admin, "space_collaboration_callout_reaction")
	setOutcomePreferences(t, f, member, "forum_discussion")
	ctx, pump := issuedNoticePump(t, f, "forum.discussion.created.v1", "post.reaction_added.v1")
	var category uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='forum_category' AND handle='help'`).Scan(&category))
	discussion := createOutcomePost(t, f, f.admin, category, "text", "New discussion", nil, true)
	assertOutcomeRetriedAfterFaceReadFailure(t, ctx, f, "forum.discussion.created.v1", discussion)
	forumFact := pump("forum.discussion.created.v1", discussion, 0)
	assertIssuedNotice(t, ctx, f, forumFact, "forum_discussion", member,
		"New discussion created: New discussion", "created a new post in the Alkemio Forum")
	const update = `mutation($id:UUID!){updatePost(id:$id,about:{displayName:"Renamed discussion"}){node{id}}}`
	require.Empty(t, f.do(t, f.admin, update, map[string]any{"id": discussion}).Errors)
	const status = `mutation($id:UUID!,$event:String!){setPostStatus(id:$id,event:$event,notify:true){id}}`
	for _, event := range []string{"unpublish", "publish"} {
		require.Empty(t, f.do(t, f.admin, status, map[string]any{"id": discussion, "event": event}).Errors)
	}
	var discussionFacts int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='forum.discussion.created.v1'`,
		discussion).Scan(&discussionFacts))
	require.Equal(t, 1, discussionFacts)
	draft := createOutcomePost(t, f, f.admin, category, "text", "Draft before intake", nil, false)
	require.Empty(t, f.do(t, f.admin, status, map[string]any{"id": draft, "event": "publish"}).Errors)
	draftFact := pump("forum.discussion.created.v1", draft, forumFact)
	var createdStatus string
	var suppressedCopies int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload->>'post_status',
		(SELECT count(*) FROM notification WHERE outbox_id=$1) +
		(SELECT count(*) FROM notification_delivery WHERE outbox_id=$1) FROM outbox WHERE id=$1`,
		draftFact).Scan(&createdStatus, &suppressedCopies))
	require.Equal(t, "draft", createdStatus)
	require.Zero(t, suppressedCopies, "publishing a draft before intake does not turn its creation into a notice")
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='forum.discussion.created.v1'`,
		draft).Scan(&discussionFacts))
	require.Equal(t, 1, discussionFacts)
	removed := createOutcomePost(t, f, f.admin, category, "text", "Removed before intake", nil, true)
	const deletePost = `mutation($id:UUID!){deletePost(id:$id){deletedId}}`
	require.Empty(t, f.do(t, f.admin, deletePost, map[string]any{"id": removed}).Errors)
	removedFact := pump("forum.discussion.created.v1", removed, draftFact)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM notification WHERE outbox_id=$1) +
		(SELECT count(*) FROM notification_delivery WHERE outbox_id=$1)`, removedFact).Scan(&suppressedCopies))
	require.Zero(t, suppressedCopies)
	post := createOutcomePost(t, f, f.admin, f.space, "text", "Reaction post", nil, true)
	const react = `mutation($id:UUID!,$reaction:String){react(post:$id,emoji:$reaction){id}}`
	require.Empty(t, f.do(t, member, react, map[string]any{"id": discussion, "reaction": "heart"}).Errors)
	assertNoOutcomeCopies(t, ctx, f, pump("post.reaction_added.v1", discussion, 0))
	require.Empty(t, f.do(t, member, react, map[string]any{"id": post, "reaction": "clapping-hands"}).Errors)
	fact := pump("post.reaction_added.v1", post, 0)
	assertOutcomeEmail(t, ctx, f, fact, "space_collaboration_callout_reaction", f.admin,
		`Reaction member reacted 👏 to your Post "Reaction post" in Invite space`, "VIEW POST")
	for _, emoji := range []any{"heart", "heart", nil} {
		require.Empty(t, f.do(t, member, react, map[string]any{"id": post, "reaction": emoji}).Errors)
	}
	var count int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='post.reaction_added.v1'`, post).Scan(&count))
	require.Equal(t, 1, count)
	channels := deliverIssuedNotices(t, ctx, f)
	require.Positive(t, channels["forum_discussion:email"])
	require.Positive(t, channels["space_collaboration_callout_reaction:email"])
}

func assertNoOutcomeCopies(t *testing.T, ctx context.Context, f *inviteFixture, id int64) {
	t.Helper()
	var copies int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM notification WHERE outbox_id=$1) +
		(SELECT count(*) FROM notification_delivery WHERE outbox_id=$1)`, id).Scan(&copies))
	require.Zero(t, copies)
}

func assertOutcomeRetriedAfterFaceReadFailure(t *testing.T, ctx context.Context, f *inviteFixture, source string, subject uuid.UUID) {
	t.Helper()
	event := app.OutboxMessage{Kind: source, AggregateID: subject}
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM outbox WHERE kind=$1 AND aggregate_id=$2 ORDER BY id DESC LIMIT 1`, source, subject).Scan(&event.ID))
	consumer := &app.NotificationConsumer{Actor: app.ActorFrom(ctx).Effective, Apply: f.store.MaterializeNotification, Logger: zap.NewNop(), Origin: issuedOrigin}
	_, err := f.pool.Exec(ctx, `ALTER TABLE "user" RENAME COLUMN first_name TO fixture_first_name_unavailable`)
	require.NoError(t, err)
	intakeErr := consumer.Handle(ctx, event)
	_, err = f.pool.Exec(ctx, `ALTER TABLE "user" RENAME COLUMN fixture_first_name_unavailable TO first_name`)
	require.NoError(t, err)
	require.ErrorContains(t, intakeErr, "column u.first_name does not exist")
	var complete bool
	var copies int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT notification_intake_complete,
		(SELECT count(*) FROM notification_delivery WHERE outbox_id=$1) FROM outbox WHERE id=$1`, event.ID).Scan(&complete, &copies))
	require.False(t, complete)
	require.Zero(t, copies)
}

func TestIssuedPollNotifications(t *testing.T) {
	t.Parallel()
	f := newOutcomePostFixture(t)
	first, _ := inviteUser(t, f.pool, "First voter")
	second, _ := inviteUser(t, f.pool, "Second voter")
	f.grant(t, first, f.space, "member")
	f.grant(t, second, f.space, "member")
	setOutcomePreferences(t, f, f.admin, "space_collaboration_poll_vote_cast_on_own_poll")
	setOutcomePreferences(t, f, first, "space_collaboration_poll_vote_cast_on_poll_i_voted_on", "space_collaboration_poll_vote_affected_by_option_change")
	setOutcomePreferences(t, f, second, "space_collaboration_poll_modified_on_poll_i_voted_on", "space_collaboration_poll_vote_affected_by_option_change")
	options := []any{map[string]any{
		"key": "options", "owner": "post", "type": "core.poll_option", "name": "default",
		"settings": map[string]any{"question": "When?", "allow_add": true},
		"values": []any{
			map[string]any{"key": "one", "value": "Morning", "sort_order": 0, "settings": map[string]any{}},
			map[string]any{"key": "two", "value": "Afternoon", "sort_order": 2147483647, "settings": map[string]any{}},
		},
	}}
	ctx, pump := issuedNoticePump(t, f, "post.poll_voted.v1", "post.poll_edited.v1")
	poll := createOutcomePost(t, f, f.admin, f.space, "poll", "Meeting poll", options, true)
	var morning, afternoon uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.id,b.id FROM choice_set cs
		JOIN choice a ON a.choice_set_id=cs.id AND a.value='Morning'
		JOIN choice b ON b.choice_set_id=cs.id AND b.value='Afternoon'
		WHERE cs.owner_entity_id=$1`, poll).Scan(&morning, &afternoon))
	const vote = `mutation($id:UUID!,$choices:[UUID!]!){vote(post:$id,options:$choices){id}}`
	require.Empty(t, f.do(t, first, vote, map[string]any{"id": poll, "choices": []uuid.UUID{morning}}).Errors)
	firstVote := pump("post.poll_voted.v1", poll, 0)
	// A voter's flags are the same on every read of the post: a second vote answers the flags its page load read.
	const flags = `mutation($id:UUID!,$choices:[UUID!]!){
 vote(post:$id,options:$choices){can{respond vote}} }`
	const reads = `query($id:UUID!){node(id:$id){... on Post{can{respond vote}}} post(id:$id){can{respond vote}}}`
	voted := f.do(t, first, flags, map[string]any{"id": poll, "choices": []uuid.UUID{morning}})
	require.Empty(t, voted.Errors)
	require.JSONEq(t, `{"vote":{"can":{"respond":true,"vote":true}}}`, string(voted.Data))
	read := f.do(t, first, reads, map[string]any{"id": poll})
	require.Empty(t, read.Errors)
	require.JSONEq(t, `{"node":{"can":{"respond":true,"vote":true}},"post":{"can":{"respond":true,"vote":true}}}`, string(read.Data))
	require.Empty(t, f.do(t, second, vote, map[string]any{"id": poll, "choices": []uuid.UUID{afternoon}}).Errors)
	secondVote := pump("post.poll_voted.v1", poll, firstVote)
	assertIssuedNotice(t, ctx, f, secondVote, "space_collaboration_poll_vote_cast_on_own_poll", f.admin,
		"Invite space: Second voter voted on your poll", "voted on your poll")
	assertIssuedNotice(t, ctx, f, secondVote, "space_collaboration_poll_vote_cast_on_poll_i_voted_on", first,
		`Invite space: Second voter also voted on "Meeting poll"`, "voted on a poll you also voted on")
	for _, refused := range [][]uuid.UUID{{morning, afternoon}, {uuid.New()}} {
		require.Equal(t, "VALIDATION", f.do(t, second, vote, map[string]any{"id": poll, "choices": refused}).code(t))
	}
	require.Empty(t, f.do(t, second, vote, map[string]any{"id": poll, "choices": []uuid.UUID{}}).Errors)
	var laterNotices int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='post.poll_voted.v1' AND id>$2`,
		poll, secondVote).Scan(&laterNotices))
	require.Zero(t, laterNotices, "rejected and withdrawn ballots emit no vote notice")
	require.Empty(t, f.do(t, second, vote, map[string]any{"id": poll, "choices": []uuid.UUID{afternoon}}).Errors)
	secondVote = pump("post.poll_voted.v1", poll, secondVote)

	const edit = `mutation($id:UUID!,$options:[PollOptionInput!]!){updatePollOptions(post:$id,options:$options){id}}`
	const duplicate = `mutation($id:UUID!){addPollOption(post:$id,value:"Morning"){id}}`
	const add = `mutation($id:UUID!){addPollOption(post:$id,value:"Evening"){id}}`
	require.Equal(t, "VALIDATION", f.do(t, f.admin, duplicate, map[string]any{"id": poll}).code(t))
	require.Equal(t, "VALIDATION", f.do(t, f.admin, add, map[string]any{"id": poll}).code(t))
	require.Equal(t, "VALIDATION", f.do(t, f.admin, edit, map[string]any{"id": poll, "options": []any{
		map[string]any{"id": morning, "value": "Morning", "sortOrder": 0},
		map[string]any{"id": afternoon, "value": "Morning", "sortOrder": 1},
	}}).code(t))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='post.poll_edited.v1'`,
		poll).Scan(&laterNotices))
	require.Zero(t, laterNotices, "rejected edits emit no edit notice")
	changedOptions := map[string]any{"id": poll, "options": []any{
		map[string]any{"id": morning, "value": "Early morning", "sortOrder": 0},
		map[string]any{"id": afternoon, "value": "Afternoon", "sortOrder": 1},
	}}
	replaceOption := map[string]any{"id": poll, "options": []any{
		map[string]any{"id": afternoon, "value": "Afternoon"},
		map[string]any{"value": "Early morning"},
	}}
	const hasBallot = `SELECT EXISTS(SELECT FROM label l JOIN choice c ON c.id=l.value_id
		WHERE l.entity_id=$1 AND l.actor_id=$2 AND l.value_id=$3 AND c.value=$4)`
	_, err := f.pool.Exec(ctx, `ALTER TABLE choice ADD CONSTRAINT fixture_poll_choice_unavailable CHECK (value<>'Early morning')`)
	require.NoError(t, err)
	require.NotEmpty(t, f.do(t, f.admin, edit, replaceOption).Errors)
	_, err = f.pool.Exec(ctx, `ALTER TABLE choice DROP CONSTRAINT fixture_poll_choice_unavailable`)
	require.NoError(t, err)
	var retainedVote bool
	require.NoError(t, f.pool.QueryRow(ctx, hasBallot, poll, first, morning, "Morning").Scan(&retainedVote))
	require.True(t, retainedVote, "a failed replacement insert must restore the removed option and its ballot")
	_, err = f.pool.Exec(ctx, `ALTER TABLE outbox ADD CONSTRAINT fixture_poll_edit_unavailable CHECK (kind<>'post.poll_edited.v1')`)
	require.NoError(t, err)
	require.NotEmpty(t, f.do(t, f.admin, edit, replaceOption).Errors)
	_, err = f.pool.Exec(ctx, `ALTER TABLE outbox DROP CONSTRAINT fixture_poll_edit_unavailable`)
	require.NoError(t, err)
	require.NoError(t, f.pool.QueryRow(ctx, hasBallot, poll, first, morning, "Morning").Scan(&retainedVote))
	require.True(t, retainedVote, "a failed notice write must retain the option and its ballot")
	require.Empty(t, f.do(t, f.admin, edit, changedOptions).Errors)
	edited := pump("post.poll_edited.v1", poll, secondVote)
	assertIssuedNotice(t, ctx, f, edited, "space_collaboration_poll_modified_on_poll_i_voted_on", second,
		"Invite space: A poll you voted on was updated", "review the changes")
	require.Empty(t, f.do(t, f.admin, add, map[string]any{"id": poll}).Errors)
	added := pump("post.poll_edited.v1", poll, edited)
	assertIssuedNotice(t, ctx, f, added, "space_collaboration_poll_modified_on_poll_i_voted_on", second,
		"Invite space: A poll you voted on was updated", "Review poll")
	var revoked int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery
		WHERE outbox_id IN ($1,$2) AND purpose='space_collaboration_poll_vote_affected_by_option_change'`, edited, added).Scan(&revoked))
	require.Zero(t, revoked, "renaming or adding an option must not issue vote revocations")
	var evening uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT c.id FROM choice_set cs JOIN choice c ON c.choice_set_id=cs.id
		WHERE cs.owner_entity_id=$1 AND c.value='Evening'`, poll).Scan(&evening))
	require.Empty(t, f.do(t, f.admin, edit, map[string]any{"id": poll, "options": []any{
		map[string]any{"id": afternoon, "value": "Late afternoon", "sortOrder": 0},
		map[string]any{"id": evening, "value": "Evening", "sortOrder": 1},
	}}).Errors)
	removed := pump("post.poll_edited.v1", poll, added)
	var affected []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT jsonb_array_elements_text(payload->'affected_actor_ids')::uuid) FROM outbox WHERE id=$1`,
		removed).Scan(&affected))
	require.Equal(t, []uuid.UUID{first}, affected, "only the removed option's voter is affected")
	assertIssuedNotice(t, ctx, f, removed, "space_collaboration_poll_vote_affected_by_option_change", first,
		`Invite space: Your vote on "Meeting poll" was affected`, "Review and re-vote")
	assertIssuedNotice(t, ctx, f, removed, "space_collaboration_poll_modified_on_poll_i_voted_on", second,
		"Invite space: A poll you voted on was updated", "review the changes")
	const question = `mutation($id:UUID!){updatePost(id:$id,content:{question:"When should we meet?"}){node{id}}}`
	require.Empty(t, f.do(t, f.admin, question, map[string]any{"id": poll}).Errors)
	questionEdited := pump("post.poll_edited.v1", poll, removed)
	assertIssuedNotice(t, ctx, f, questionEdited, "space_collaboration_poll_modified_on_poll_i_voted_on", second,
		"Invite space: A poll you voted on was updated", "Review poll")
	const closePoll = `mutation($id:UUID!){setPollStatus(post:$id,event:"close"){id}}`
	require.Empty(t, f.do(t, f.admin, closePoll, map[string]any{"id": poll}).Errors)
	closed := pump("post.poll_edited.v1", poll, questionEdited)
	assertIssuedNotice(t, ctx, f, closed, "space_collaboration_poll_modified_on_poll_i_voted_on", second,
		"Invite space: A poll you voted on was updated", "Review poll")
	require.Empty(t, f.do(t, f.admin, closePoll, map[string]any{"id": poll}).Errors)
	require.NotEmpty(t, f.do(t, first, vote, map[string]any{"id": poll, "choices": []uuid.UUID{afternoon}}).Errors)
	for _, option := range []map[string]any{{"id": afternoon, "value": "After lunch"}, {"value": "After lunch"}} {
		require.Equal(t, "VALIDATION", f.do(t, f.admin, edit, map[string]any{"id": poll, "options": []any{
			option, map[string]any{"id": evening, "value": "Evening"},
		}}).code(t))
	}
	require.NoError(t, f.pool.QueryRow(ctx, hasBallot, poll, second, afternoon, "Late afternoon").Scan(&retainedVote))
	require.True(t, retainedVote, "a closed poll keeps the option and its ballot")
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind IN ('post.poll_voted.v1','post.poll_edited.v1') AND id>$2`,
		poll, closed).Scan(&laterNotices))
	require.Zero(t, laterNotices)
	require.Positive(t, deliverIssuedNotices(t, ctx, f)["space_collaboration_poll_vote_affected_by_option_change:email"])
}

func newOutcomePostFixture(t *testing.T) *inviteFixture {
	t.Helper()
	f := newInviteFixture(t)
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	core, err := f.store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	editSchemas, err := f.store.CompilePostEditSchemas(ctx)
	require.NoError(t, err)
	enableIssuedNotificationGraph(t, f, &app.PostService{Repository: f.store, Tx: f.store, Schemas: registry.Schemas, EditSchemas: editSchemas})
	membershipSpaceFacts(t, f, f.space, `{"allow_callouts":true,"parent_rights_policy":"inherit"}`)
	_, err = f.pool.Exec(t.Context(), `WITH phases AS (
		INSERT INTO choice_set(attribute_type_id,owner_entity_id)
		SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id)
		INSERT INTO choice(choice_set_id,value,sort_order,created_by) SELECT id,'First',0,$2 FROM phases`, f.space, f.admin)
	require.NoError(t, err)
	return f
}

func createOutcomePost(t *testing.T, f *inviteFixture, actor, parent uuid.UUID, kindName, title string, choiceSets []any, publish bool) uuid.UUID {
	t.Helper()
	if choiceSets == nil {
		choiceSets = []any{}
	}
	blueprint := map[string]any{"v": 1, "root": "post",
		"nodes": []any{map[string]any{"key": "post", "parent": nil, "type": "post",
			"data":    map[string]any{"content_kind": kindName, "settings": map[string]any{}, "response_policy": map[string]any{}},
			"profile": map[string]any{"display_name": title}, "attributes": []any{}}},
		"choiceSets": choiceSets, "labels": []any{}, "references": []any{}, "links": []any{}, "defaults": []any{}, "files": []any{},
		"assets": map[string]any{}, "artifacts": map[string]any{}, "bindings": map[string]any{"assets": map[string]any{}, "documents": map[string]any{}},
	}
	input := map[string]any{"parent": parent, "blueprint": blueprint, "publish": publish}
	if parent == f.space {
		var stage uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
			WHERE cs.owner_entity_id=$1 AND c.value='First'`, parent).Scan(&stage))
		input["stage"] = stage
	}
	answer := f.do(t, actor, `mutation($input:CreatePostInput!){createPost(input:$input){node{id}}}`, map[string]any{"input": input})
	require.Empty(t, answer.Errors)
	var result struct {
		CreatePost struct{ Node struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(answer.Data, &result))
	return result.CreatePost.Node.ID
}

func setOutcomePreferences(t *testing.T, f *inviteFixture, actor uuid.UUID, names ...string) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
		SELECT $1,id,options->'channels' ? 'inapp',options->'channels' ? 'email',options->'channels' ? 'push'
		FROM attribute_type WHERE namespace='core' AND kind='notification' AND name=ANY($2::text[])`, actor, names)
	require.NoError(t, err)
}

func assertOutcomeEmail(t *testing.T, ctx context.Context, f *inviteFixture, id int64, purpose string, recipient uuid.UUID, subject, text string) {
	t.Helper()
	var payload json.RawMessage
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload FROM notification_delivery
		WHERE outbox_id=$1 AND purpose=$2 AND recipient_id=$3 AND channel='email'`, id, purpose, recipient).Scan(&payload))
	gotSubject, body := issuedEmailText(t, payload)
	decoded, err := new(mime.WordDecoder).DecodeHeader(gotSubject)
	require.NoError(t, err)
	require.Equal(t, subject, decoded)
	require.Contains(t, body, text)
}
