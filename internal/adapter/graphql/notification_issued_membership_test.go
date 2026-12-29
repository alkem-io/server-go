package graphql_test

import (
	"context"
	"encoding/json"
	"html"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/secretbox"
)

const (
	requestNoticeFact = "membership.requested.v1"
	joinedNoticeFact  = "member.joined.v1"
)

func enableIssuedNotificationGraph(t *testing.T, f *inviteFixture, posts *app.PostService) {
	t.Helper()
	read := &app.SubtreeService{Repository: f.store, Faces: f.store, Accounts: f.store, Posts: posts}
	boot := &app.BootService{Reader: read, Repository: f.store, Domain: "platform.test"}
	guard := &app.AuthzGuard{Access: f.store.Credentials(), Logger: zap.NewNop()}
	if posts != nil {
		posts.Boot = boot
	}
	key, err := secretbox.NewKey(app.MCPCursorKeyVersion, make([]byte, 32))
	require.NoError(t, err)
	svc := &app.Services{Boot: boot, Subtree: read, Guard: guard, Viewer: &app.ViewerService{Reader: f.store, Subtree: read, Accounts: f.store},
		Membership:      &app.MembershipService{Repository: f.store, Boot: boot, Repo: f.store, Guard: guard, Reader: f.store},
		MembershipRoles: &app.MembershipRoleService{Tx: f.store, Reader: f.store},
		Post:            posts, Notifications: &app.NotificationService{Repo: f.store.Notifications(), PreviewCursorKey: key}}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: svc}, Directives: resolver.Directives(),
	}), true, false, f.store.WithQueryRead)
}

func issuedNoticePump(t *testing.T, f *inviteFixture, sources ...string) (context.Context, func(string, uuid.UUID, int64) int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	core, err := f.store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	ctx = app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
	_, err = f.pool.Exec(ctx, `SELECT setval(pg_get_serial_sequence('outbox','id'),
		('x'||substr(md5($1),1,12))::bit(48)::bigint * 1000 + 1, false)`, f.space.String())
	require.NoError(t, err)
	worker := &app.NotificationConsumer{Actor: core, Apply: f.store.MaterializeNotification, Logger: zap.NewNop(), Origin: issuedOrigin}
	publish := issuedNotificationIntake(t, ctx, worker, f.store, sources...)
	return ctx, func(source string, subject uuid.UUID, after int64) int64 {
		t.Helper()
		event := app.OutboxMessage{Kind: source, AggregateID: subject}
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT id,payload,created_at FROM outbox
			WHERE kind=$1 AND aggregate_id=$2 AND id>$3 ORDER BY id DESC LIMIT 1`, source, subject, after).
			Scan(&event.ID, &event.Payload, &event.CreatedAt))
		publish(event)
		var complete bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT notification_intake_complete FROM outbox WHERE id=$1`, event.ID).Scan(&complete))
		require.True(t, complete, source)
		return event.ID
	}
}

func assertIssuedNotice(t *testing.T, ctx context.Context, f *inviteFixture, id int64, purpose string, recipient uuid.UUID, subject string, texts ...string) {
	t.Helper()
	var email json.RawMessage
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload FROM notification_delivery
		WHERE outbox_id=$1 AND purpose=$2 AND recipient_id=$3 AND channel='email'`, id, purpose, recipient).Scan(&email))
	gotSubject, body := issuedEmailText(t, email)
	require.Equal(t, subject, gotSubject)
	for _, text := range texts {
		require.Contains(t, html.UnescapeString(body), text)
	}
	answer := f.do(t, recipient, `{notifications(first:50){edges{node{type payload}}}}`, nil)
	require.Empty(t, answer.Errors)
	require.Contains(t, string(answer.Data), `"type":"`+purpose+`"`)
}

func TestIssuedMembershipNotifications(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	enableIssuedNotificationGraph(t, f, nil)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","parent_rights_policy":"inherit"}`)
	ctx, pump := issuedNoticePump(t, f, requestNoticeFact, joinedNoticeFact)
	makeUser := func(name string) uuid.UUID {
		actor, _ := inviteUser(t, f.pool, name)
		return actor
	}
	invite := func(scope, admin, actor uuid.UUID) uuid.UUID {
		t.Helper()
		answer := f.do(t, admin, inviteMutation, map[string]any{
			"resource": scope, "input": map[string]any{"actors": []uuid.UUID{actor}, "message": "Welcome to the group"},
		})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var result struct {
			Invite []struct {
				Outcome string
				Request struct{ ID uuid.UUID }
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &result))
		require.Len(t, result.Invite, 1)
		require.Equal(t, "SENT", result.Invite[0].Outcome)
		return result.Invite[0].Request.ID
	}
	apply := func(scope, actor uuid.UUID, answers ...map[string]any) {
		t.Helper()
		const doc = `mutation($actor:UUID!,$target:UUID!,$answers:JSON!){apply(actor:$actor,target:$target,answers:$answers){request{id}}}`
		if answers == nil {
			answers = []map[string]any{}
		}
		require.Empty(t, f.do(t, actor, doc, map[string]any{"actor": actor, "target": scope, "answers": answers}).Errors)
	}
	applicant := makeUser("Applicant")
	apply(f.space, applicant)
	last := pump(requestNoticeFact, f.space, 0)
	assertIssuedNotice(t, ctx, f, last, "membership_requested", f.admin, "Invite space: Application from First", "We have received an application")
	invitee := makeUser("Registered invitee")
	invite(f.space, f.admin, invitee)
	last = pump(requestNoticeFact, f.space, last)
	assertIssuedNotice(t, ctx, f, last, "invitation_received", invitee, "Invitation to join Invite space", "Welcome to the group", "click here to accept or decline", issuedOrigin+"/home?dialog=invitations")
	var count int
	for _, removeSource := range []bool{false, true} {
		request := invite(f.space, f.admin, makeUser("Unavailable invitation"))
		if removeSource {
			_, err := f.pool.Exec(ctx, `DELETE FROM entity WHERE id=$1`, request)
			require.NoError(t, err)
		} else {
			require.Empty(t, f.do(t, f.admin, respondMutation, map[string]any{"id": request, "event": "cancel"}).Errors)
		}
		last = pump(requestNoticeFact, f.space, last)
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1`, last).Scan(&count))
		require.Zero(t, count)
	}

	optedOut := makeUser("Opted-out invitee")
	_, err := f.pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
		SELECT $1,id,false,false,false FROM attribute_type WHERE kind='notification' AND name='invitation_received'`, optedOut)
	require.NoError(t, err)
	invite(f.space, f.admin, optedOut)
	last = pump(requestNoticeFact, f.space, last)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1`, last).Scan(&count))
	require.Zero(t, count)

	orphan := inviteOrganization(t, f.pool, uuid.Nil, "Org without admins")
	invite(f.space, f.admin, orphan)
	last = pump(requestNoticeFact, f.space, last)
	assertSupport := func(id int64, purpose, wantSubject, wantBody string) {
		t.Helper()
		var payload json.RawMessage
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload FROM notification_delivery
			WHERE outbox_id=$1 AND purpose=$2 AND recipient_id IS NULL AND channel='email' AND destination_key=$3`,
			id, purpose, kind.PlatformSupportDestination).Scan(&payload))
		subject, body := issuedEmailText(t, payload)
		require.Equal(t, wantSubject, subject)
		require.Contains(t, body, wantBody)
	}
	assertSupport(last, "organization_invited_to_space", "Invitation for Org without admins to join Invite space",
		"platform administrators cannot accept or decline it")
	apply(orphan, applicant)
	orgApplication := pump(requestNoticeFact, orphan, 0)
	assertSupport(orgApplication, "organization_associate_application", "Applicant applied to associate with Org without admins",
		"This organisation currently has no administrators.")

	orgAdmin := makeUser("Organization administrator")
	otherAdmin := makeUser("Other organization administrator")
	org := inviteOrganization(t, f.pool, orgAdmin, "Partner organization")
	f.grant(t, otherAdmin, org, "admin")
	orgOwner := makeUser("Organization owner")
	f.grant(t, orgOwner, org, "associate", "owner")
	invitation := invite(f.space, f.admin, org)
	last = pump(requestNoticeFact, f.space, last)
	assertIssuedNotice(t, ctx, f, last, "organization_invited_to_space", orgAdmin,
		"Invitation for Partner organization to join Invite space", "Welcome to the group")
	require.Equal(t, "ACCEPTED", f.respond(t, orgAdmin, invitation, "accept").RespondToRequest.Request.State)
	joined := pump(joinedNoticeFact, f.space, last)
	assertIssuedNotice(t, ctx, f, joined, "organization_invited_to_space", otherAdmin, "Partner organization has joined Invite space", "accepted the invitation")

	combined := inviteOrganization(t, f.pool, orgAdmin, "Combined invitation organization")
	subspace := f.subspace(t)
	f.grant(t, orgAdmin, f.space, "member")
	f.grant(t, orgAdmin, subspace, "member")
	answer := f.do(t, f.admin, inviteMutation, map[string]any{"resource": subspace, "input": map[string]any{
		"actors": []uuid.UUID{combined}, "roles": []string{"lead"},
	}})
	require.Empty(t, answer.Errors)
	combinedFact := pump(requestNoticeFact, subspace, 0)
	assertIssuedNotice(t, ctx, f, combinedFact, "organization_invited_to_space", orgAdmin,
		"Invitation for Combined invitation organization to join Invite subspace", "Member + Lead", "Accepting joins:", "Invite space")

	otherInvitee := makeUser("Associate invitee")
	invite(org, orgAdmin, otherInvitee)
	associateInvite := pump(requestNoticeFact, org, 0)
	assertIssuedNotice(t, ctx, f, associateInvite, "user_membership_organization_associate_invitation_received",
		otherInvitee, "You are invited to associate with Partner organization", "Welcome to the group",
		`<a class="action-button" style="color:#ffffff;background-color:#1d384a"`) // the button's white text is inline, so Gmail keeps it (#365)
	_, err = f.pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
		SELECT $1,id,false,false,false FROM attribute_type WHERE kind='notification' AND name='organization_associate_application'`, otherAdmin)
	require.NoError(t, err)
	const applicationNote = "I can help with <research> & testing."
	apply(org, applicant, map[string]any{"question": "Note", "sort_order": 0, "value": applicationNote})
	orgApplication = pump(requestNoticeFact, org, associateInvite)
	assertIssuedNotice(t, ctx, f, orgApplication, "organization_associate_application", orgAdmin,
		"Applicant applied to associate with Partner organization", "applied to associate", applicationNote)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery
		WHERE outbox_id=$1 AND (recipient_id=$2 OR destination_key=$3)`,
		orgApplication, otherAdmin, kind.PlatformSupportDestination).Scan(&count))
	require.Zero(t, count)
	var application uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT request.id FROM membership_request request
		JOIN entity e ON e.id=request.id WHERE request.actor_id=$1 AND e.parent_id=$2`,
		applicant, org).Scan(&application))
	require.Equal(t, "APPROVED", f.respond(t, orgAdmin, application, "approve").RespondToRequest.Request.State)
	associateJoined := pump(joinedNoticeFact, org, orgApplication)
	assertIssuedNotice(t, ctx, f, associateJoined, "organization_admin_associate_joined", otherAdmin,
		"Applicant has joined Partner organization", "as an associate")
	// These organisation notices stay with admins: an owner who is not an admin gets none of them (#394).
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM notification WHERE recipient_id=$1)+
		(SELECT count(*) FROM notification_delivery WHERE recipient_id=$1)`, orgOwner).Scan(&count))
	require.Zero(t, count)

	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"open"}`)
	member := makeUser("Joining member")
	const join = `mutation($actor:UUID!,$space:UUID!){joinSpace(actor:$actor,space:$space){node{id}}}`
	require.Empty(t, f.do(t, member, join, map[string]any{"actor": member, "space": f.space}).Errors)
	spaceJoined := pump(joinedNoticeFact, f.space, joined)
	assertIssuedNotice(t, ctx, f, spaceJoined, "member_joined", f.admin, `User "Joining member" joined Invite space`, "has joined")

	vcAdmin, vcAccount := inviteUser(t, f.pool, "VC account admin")
	var vc uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph($1,NULL,'Invited VC','generic','{}','none',p_created_by=>$2)->>'agent_id')::uuid`,
		vcAccount, vcAdmin).Scan(&vc))
	_, err = f.pool.Exec(ctx, `WITH p AS (INSERT INTO license_plan(name,scope) VALUES($1,'space') RETURNING id),
		e AS (INSERT INTO plan_entitlement(plan_id,entitlement) SELECT id,'space-flag-virtual-contributor-access' FROM p)
		INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$2 FROM p`, "vc-access-"+uuid.NewString(), f.space)
	require.NoError(t, err)
	invite(f.space, f.admin, vc)
	vcInvitation := pump(requestNoticeFact, f.space, spaceJoined)
	assertIssuedNotice(t, ctx, f, vcInvitation, "vc_invited", vcAdmin, "Invitation for Virtual Contributor to join Invite space", "Invited VC")

	gone := makeUser("Retired invitee")
	invite(f.space, f.admin, gone)
	_, err = f.pool.Exec(ctx, `DELETE FROM entity WHERE id=$1`, gone)
	require.NoError(t, err)
	goneFact := pump(requestNoticeFact, f.space, vcInvitation)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1`, goneFact).Scan(&count))
	require.Zero(t, count)

	delivered := deliverIssuedNotices(t, ctx, f)
	require.Positive(t, delivered["invitation_received:email"])
	require.Positive(t, delivered["organization_invited_to_space:email"])
	require.Positive(t, delivered["organization_associate_application:email"])
}

func deliverIssuedNotices(t *testing.T, ctx context.Context, f *inviteFixture) map[string]int {
	t.Helper()
	delivered := map[string]int{}
	var delivering sync.Mutex // the drain sends each delivery on its own
	delivery := &app.NotificationDeliveryWorker{Store: f.store, Policy: app.NotificationDeliveryPolicy{Attempts: 5, MaxAgeSeconds: 86400},
		Send: func(_ context.Context, row app.NotificationDelivery) error {
			delivering.Lock()
			defer delivering.Unlock()
			delivered[row.Purpose+":"+row.Channel]++
			return nil
		}}
	require.NoError(t, delivery.Drain(ctx))
	return delivered
}

func TestOrganizationAdminNoticesHideAfterRoleLoss(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	enableIssuedNotificationGraph(t, f, nil)
	org := inviteOrganization(t, f.pool, f.admin, "Membership notice organization")
	admin, _ := inviteUser(t, f.pool, "Associate admin")
	f.grant(t, admin, org, "associate")
	f.grant(t, admin, org, "admin")
	applicant, _ := inviteUser(t, f.pool, "Organization applicant")
	ctx, pump := issuedNoticePump(t, f, requestNoticeFact)
	const apply = `mutation($actor:UUID!,$target:UUID!){apply(actor:$actor,target:$target,answers:[]){request{id}}}`
	require.Empty(t, f.do(t, applicant, apply, map[string]any{"actor": applicant, "target": org}).Errors)
	pump(requestNoticeFact, org, 0)
	read := func() string {
		t.Helper()
		result := f.do(t, admin, `{notifications(categories:[ORGANIZATION]){edges{node{type}}}}`, nil)
		require.Empty(t, result.Errors)
		return string(result.Data)
	}
	const purpose = `"type":"organization_associate_application"`
	require.Contains(t, read(), purpose)
	_, err := f.pool.Exec(ctx, "DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='admin'", admin, org)
	require.NoError(t, err)
	require.NotContains(t, read(), purpose)
	f.grant(t, admin, org, "admin")
	// A credential lost outside a role change (a raw delete here, as on expiry) only hides the notice; a role change deletes it (#24).
	require.Contains(t, read(), purpose, "the notice stays stored and is visible once the admin role returns")
}

// A top-level space is closed to its parent rights: an invitee or a declined applicant holds READ_META on it,
// never READ, and must still receive the notices addressed to them (by email and in the inbox).
func TestIssuedMembershipNoticesReachOutsidersOfClosedSpace(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	enableIssuedNotificationGraph(t, f, nil)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","parent_rights_policy":"closed"}`)
	ctx, pump := issuedNoticePump(t, f, requestNoticeFact, "membership.decided.v1", "chat.message.changed.v1")
	delivered := func(id int64, purpose string, recipient uuid.UUID) {
		t.Helper()
		var count int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery
			WHERE outbox_id=$1 AND purpose=$2 AND recipient_id=$3 AND channel='email'`, id, purpose, recipient).Scan(&count))
		require.Equal(t, 1, count, purpose)
		answer := f.do(t, recipient, `{notifications(first:50){edges{node{type}}}}`, nil)
		require.Empty(t, answer.Errors)
		require.Contains(t, string(answer.Data), `"type":"`+purpose+`"`)
	}

	invitee, _ := inviteUser(t, f.pool, "Closed space invitee")
	answer := f.do(t, f.admin, inviteMutation, map[string]any{
		"resource": f.space, "input": map[string]any{"actors": []uuid.UUID{invitee}},
	})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	last := pump(requestNoticeFact, f.space, 0)
	delivered(last, "invitation_received", invitee)

	applicant, _ := inviteUser(t, f.pool, "Closed space applicant")
	const applyDoc = `mutation($actor:UUID!,$target:UUID!,$answers:JSON!){apply(actor:$actor,target:$target,answers:$answers){request{id}}}`
	answer = f.do(t, applicant, applyDoc, map[string]any{"actor": applicant, "target": f.space, "answers": []any{}})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var applied struct {
		Apply struct{ Request struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(answer.Data, &applied))
	pump(requestNoticeFact, f.space, last)
	require.Equal(t, "REJECTED", f.respond(t, f.admin, applied.Apply.Request.ID, "reject").RespondToRequest.Request.State)
	delivered(pump("membership.decided.v1", f.space, 0), "user_membership_space_community_joined", applicant)

	// The widening stops at the declaration. With invitation_received's source_privilege removed, the purpose falls
	// back to READ: a second invitee gets nothing at intake, and the first invitee's notice drops out of their inbox.
	// A wrong default or a COALESCE on the wrong side would keep both.
	_, err := f.pool.Exec(ctx, `UPDATE attribute_type SET options=options-'source_privilege'
		WHERE kind='notification' AND namespace='core' AND name='invitation_received'`)
	require.NoError(t, err)
	undeclared, _ := inviteUser(t, f.pool, "Undeclared purpose invitee")
	answer = f.do(t, f.admin, inviteMutation, map[string]any{
		"resource": f.space, "input": map[string]any{"actors": []uuid.UUID{undeclared}},
	})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	withheld := pump(requestNoticeFact, f.space, last)
	var count int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM notification WHERE outbox_id=$1)+
		(SELECT count(*) FROM notification_delivery WHERE outbox_id=$1)`, withheld).Scan(&count))
	require.Zero(t, count, "a READ-gated purpose must not reach a READ_META holder at intake")
	inbox := f.do(t, invitee, `{notifications(first:50){edges{node{type}}}}`, nil)
	require.Empty(t, inbox.Errors)
	require.NotContains(t, string(inbox.Data), `"type":"invitation_received"`, "the inbox hides a READ-gated notice from a READ_META holder")
}
