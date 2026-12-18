package graphql_test

import (
	"context"
	"encoding/json"
	"html"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestIssuedContentNotifications(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newInviteFixture(t)
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	enableIssuedNotificationGraph(t, f, &app.PostService{Repository: f.store, Tx: f.store, Schemas: registry.Schemas})
	membershipSpaceFacts(t, f, f.space, `{"allow_callouts":true,"parent_rights_policy":"inherit"}`)
	var stage uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `WITH phases AS (
		INSERT INTO choice_set(attribute_type_id,owner_entity_id)
		SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='stage'
		RETURNING id)
		INSERT INTO choice(choice_set_id,value,sort_order,created_by)
		SELECT id,'First',0,$2 FROM phases RETURNING id`, f.space, f.admin).Scan(&stage))

	member, _ := inviteUser(t, f.pool, "Post member")
	contributor, _ := inviteUser(t, f.pool, "Post contributor")
	f.grant(t, contributor, f.space, "member")
	f.grant(t, member, f.space, "member")
	_, err = f.pool.Exec(t.Context(), `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
		SELECT $1,id,true,true,true FROM attribute_type WHERE kind='notification' AND name IN ('post_published','response_received')`, member)
	require.NoError(t, err)
	ctx, pump := issuedNoticePump(t, f, "post.published.v1", "post.response.created.v1", "activity.calendar.event.created.v1")
	create := func(actor, parent uuid.UUID, postKind, title string, data map[string]any, notify bool) uuid.UUID {
		t.Helper()
		data["content_kind"] = postKind
		data["settings"] = map[string]any{}
		attributes := []any{}
		if answers, ok := data["fixture_answers"]; ok {
			attributes = []any{map[string]any{"type": "core.form_answers", "value": answers}}
			delete(data, "fixture_answers")
		}
		if data["response_policy"] == nil {
			data["response_policy"] = map[string]any{}
		}
		blueprint := map[string]any{"v": 1, "root": "post",
			"nodes": []any{map[string]any{"key": "post", "parent": nil, "type": "post", "data": data,
				"profile": map[string]any{"display_name": title}, "attributes": attributes}},
			"choiceSets": []any{}, "labels": []any{}, "references": []any{}, "links": []any{}, "defaults": []any{}, "files": []any{},
			"assets": map[string]any{}, "artifacts": map[string]any{}, "bindings": map[string]any{"assets": map[string]any{}, "documents": map[string]any{}},
		}
		if postKind == "form_response" {
			delete(blueprint["nodes"].([]any)[0].(map[string]any), "profile")
		}
		input := map[string]any{"parent": parent, "blueprint": blueprint, "publish": true, "notify": notify}
		if parent == f.space {
			input["stage"] = stage
		}
		answer := f.do(t, actor, `mutation($input:CreatePostInput!){createPost(input:$input){node{id}}}`, map[string]any{"input": input})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var result struct {
			CreatePost struct{ Node struct{ ID uuid.UUID } }
		}
		require.NoError(t, json.Unmarshal(answer.Data, &result))
		return result.CreatePost.Node.ID
	}
	callout := create(f.admin, f.space, "text", "Notice callout", map[string]any{"response_kind": "text",
		"response_policy": map[string]any{"who": "members", "accept_new": true}}, true)
	publication := pump("post.published.v1", callout, 0)
	assertIssuedNotice(t, ctx, f, publication, "post_published", member, `Invite space - New Post is published "Notice callout", have a look!`, "Notice callout")
	_, err = f.pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
		SELECT $1,id,true,true,true FROM attribute_type WHERE kind='notification'
		AND name='space_admin_collaboration_callout_contribution_created'`, f.admin)
	require.NoError(t, err)
	response := create(contributor, callout, "text", "New response", map[string]any{}, true)
	responseFact := pump("post.response.created.v1", response, 0)
	assertIssuedNotice(t, ctx, f, responseFact, "response_received", member, "Invite space: New post contribution created by First, have a look!", "New response")
	assertIssuedNotice(t, ctx, f, responseFact, "space_admin_collaboration_callout_contribution_created", f.admin, "Invite space: New post contribution created by First", "New response")
	calendar := create(f.admin, f.space, "event", "Notice event", map[string]any{"starts_on": "2026-12-01"}, true)
	event := pump("activity.calendar.event.created.v1", calendar, 0)
	assertIssuedNotice(t, ctx, f, event, "space_community_calendar_events", member, "New event scheduled in Invite space", "1 December 2026 (CET)", "/calendar/event/"+calendar.String()+"/ics",
		"https://calendar.google.com/calendar/", "https://outlook.office.com/calendar/")
	timed := create(f.admin, f.space, "event", "Timed event", map[string]any{
		"starts_at": "2026-12-01T12:00:00Z", "ends_at": "2026-12-01T13:00:00Z", "timezone": "UTC",
	}, true)
	// the email's location is the page's (legacy formatLocation on the event profile), not just city and country
	_, err = f.pool.Exec(ctx, `UPDATE profile SET location='{"addressLine1":"Main 1","city":"Delft","postalCode":"2611","country":"NL"}' WHERE entity_id=$1`, timed)
	require.NoError(t, err)
	timedFact := pump("activity.calendar.event.created.v1", timed, event)
	assertIssuedNotice(t, ctx, f, timedFact, "space_community_calendar_events", member, "New event scheduled in Invite space",
		"1 December 2026 at 13:00 (CET) - 1 December 2026 at 14:00 (CET)", "Where:</b> Main 1, Delft, 2611, NL")
	question := uuid.New()
	form := create(f.admin, f.space, "form", "Notice form", map[string]any{
		"response_policy": map[string]any{"read": "all", "who": "members", "accept_new": true},
		"response_defaults": map[string]any{"title": "Feedback", "questions": []any{map[string]any{
			"id": question, "prompt": "How was it?", "type": "short_text", "required": true,
		}}},
	}, false)
	submission := create(contributor, form, "form_response", "", map[string]any{"acknowledged_visibility": "members",
		"fixture_answers": []any{map[string]any{"questionID": question, "text": "private fixture answer"}}}, true)
	formFact := pump("post.response.created.v1", submission, 0)
	const formPurpose = "space_admin_collaboration_callout_form_response_received"
	assertIssuedNotice(t, ctx, f, formFact, formPurpose, f.admin,
		`Invite space - New Form response to "Notice form"`, "Notice form")
	inbox := f.do(t, f.admin, `{notifications(first:50){edges{node{type payload}}}}`, nil)
	require.Empty(t, inbox.Errors)
	var notices struct {
		Notifications struct {
			Edges []struct {
				Node struct {
					Type    string
					Payload struct{ Refs map[string][]uuid.UUID }
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(inbox.Data, &notices))
	var postRefs []uuid.UUID
	for _, edge := range notices.Notifications.Edges {
		if edge.Node.Type == formPurpose {
			postRefs = edge.Node.Payload.Refs["posts"]
		}
	}
	require.Equal(t, []uuid.UUID{form}, postRefs)
	profile := f.do(t, f.admin, `query($id:UUID!){node(id:$id){... on Post{about{displayName}}}}`, map[string]any{"id": postRefs[0]})
	require.Empty(t, profile.Errors)
	require.JSONEq(t, `{"node":{"about":{"displayName":"Notice form"}}}`, string(profile.Data))
	const receipt = "user_collaboration_callout_form_response_receipt"
	var receiptEmail json.RawMessage
	var submittedAt time.Time
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload FROM notification_delivery
 WHERE outbox_id=$1 AND purpose=$2 AND recipient_id=$3 AND channel='email'`, formFact, receipt, contributor).Scan(&receiptEmail))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (payload->>'occurred_at')::timestamptz FROM outbox WHERE id=$1`, formFact).Scan(&submittedAt))
	receiptSubject, receiptBody := issuedEmailText(t, receiptEmail)
	require.Equal(t, `Invite space - Your response to "Notice form" was received`, receiptSubject)
	require.Contains(t, html.UnescapeString(receiptBody), "Members of Invite space can read your response")
	require.Contains(t, receiptBody, submittedAt.UTC().Format("2 January 2006, 15:04 UTC"))
	require.NotContains(t, receiptBody, "private fixture answer")
	assertNotificationPreview(t, f, formFact, submission, contributor)
	var privateCopies int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery
		WHERE outbox_id=$1 AND (purpose='response_received' OR purpose='space_admin_collaboration_callout_contribution_created'
		OR payload::text LIKE '%private fixture answer%')`, formFact).Scan(&privateCopies))
	require.Zero(t, privateCopies)
	// A retained draft with document content uses the authored framing type when published via GraphQL.
	var memo uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
		SELECT create_entity_with_profile('post',$1,'notice-memo','Notice memo',p_created_by=>$2),'document'
		RETURNING id`, f.space, f.admin).Scan(&memo))
	_, err = f.pool.Exec(ctx, `INSERT INTO document(id,doc_type,role)
		SELECT create_entity_with_profile('document',$1,NULL,'Memo',p_created_by=>$2,p_doc_type=>'richtext'),'richtext','content'`,
		memo, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
		VALUES($1,'post','draft_filter',ROW('string',NULL,NULL,'draft')::authz_scalar)
		ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, memo)
	require.NoError(t, err)
	publish := `mutation($id:UUID!){setPostStatus(id:$id,event:"publish",notify:true){id status}}`
	require.Empty(t, f.do(t, f.admin, publish, map[string]any{"id": memo}).Errors)
	memoFact := pump("post.published.v1", memo, 0)
	assertIssuedNotice(t, ctx, f, memoFact, "post_published", member,
		`Invite space - New memo is published "Notice memo", have a look!`, "published a new memo")

	quiet := create(f.admin, f.space, "text", "Quiet publication", map[string]any{}, false)
	quietFact := pump("post.published.v1", quiet, 0)
	var count int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1`, quietFact).Scan(&count))
	require.Zero(t, count)
	missing := create(f.admin, f.space, "text", "Removed post", map[string]any{}, true)
	_, err = f.pool.Exec(ctx, `DELETE FROM entity WHERE id=$1`, missing)
	require.NoError(t, err)
	missingFact := pump("post.published.v1", missing, 0)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1`, missingFact).Scan(&count))
	require.Zero(t, count)

	missingProfile := create(f.admin, f.space, "text", "Missing post face", map[string]any{}, true)
	var pendingID int64
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM outbox WHERE kind='post.published.v1' AND aggregate_id=$1`, missingProfile).Scan(&pendingID))
	_, err = f.pool.Exec(ctx, `ALTER TABLE profile RENAME TO notice_profile_unavailable`)
	require.NoError(t, err)
	_, applyErr := f.store.MaterializeNotification(ctx, pendingID, issuedOrigin)
	_, err = f.pool.Exec(ctx, `ALTER TABLE notice_profile_unavailable RENAME TO profile`)
	require.NoError(t, err)
	require.Error(t, applyErr)
	var completed bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT notification_intake_complete FROM outbox WHERE id=$1`, pendingID).Scan(&completed))
	require.False(t, completed)
	_, err = f.pool.Exec(ctx, `DELETE FROM profile WHERE entity_id=$1`, missingProfile)
	require.NoError(t, err)
	require.Equal(t, pendingID, pump("post.published.v1", missingProfile, 0))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1`, pendingID).Scan(&count))
	require.Zero(t, count)
	delivered := deliverIssuedNotices(t, ctx, f)
	for _, purpose := range []string{"post_published", "response_received", "space_admin_collaboration_callout_contribution_created",
		"space_admin_collaboration_callout_form_response_received", "space_community_calendar_events"} {
		require.Positive(t, delivered[purpose+":email"], purpose)
		require.Positive(t, delivered[purpose+":push"], purpose)
	}
}

func assertNotificationPreview(t *testing.T, f *inviteFixture, outbox int64, source, submitter uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'settings-admin')`, f.admin)
	require.NoError(t, err)
	operator, _ := inviteUser(t, f.pool, "Preview operator")
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'settings-admin'),($1,$2,'member')`, operator, f.space)
	require.NoError(t, err)
	var payload json.RawMessage
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload FROM outbox WHERE id=$1`, outbox).Scan(&payload))
	const query = `query($event: NotificationRecipientsInput!) {
 notificationRecipients(eventData:$event) { emailRecipients{id} inAppRecipients{id} pushRecipients{id} }
}`
	vars := map[string]any{"event": map[string]any{"sourceKind": "post.response.created.v1", "entityId": source, "context": payload}}
	require.Equal(t, "FORBIDDEN", f.do(t, submitter, query, vars).code(t))
	counts := func() []int {
		var values []int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY[(SELECT count(*) FROM outbox),
 (SELECT count(*) FROM notification), (SELECT count(*) FROM notification_delivery)]`).Scan(&values))
		return values
	}
	before := counts()
	answer := f.do(t, f.admin, query, vars)
	require.Equal(t, 9, answer.Extensions.SQLQueries)
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range cap(samples) {
		started := time.Now()
		timed := f.do(t, f.admin, query, vars)
		samples = append(samples, testkit.BudgetSample{
			SQLQueries: timed.Extensions.SQLQueries, SQLControls: timed.Extensions.SQLControls, Elapsed: time.Since(started),
		})
		require.Empty(t, timed.Errors)
	}
	testkit.AssertBudget(t, query, "preview a form response", samples)
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var result struct {
		NotificationRecipients map[string][]struct{ ID uuid.UUID }
	}
	require.NoError(t, json.Unmarshal(answer.Data, &result))
	for _, channel := range []struct{ field, name string }{{"emailRecipients", "email"}, {"inAppRecipients", "inapp"}, {"pushRecipients", "push"}} {
		var targets []uuid.UUID
		sql := `SELECT ARRAY(SELECT DISTINCT recipient_id FROM notification_delivery WHERE outbox_id=$1 AND channel=$2)`
		args := []any{outbox, channel.name}
		if channel.name == "inapp" {
			sql, args = `SELECT ARRAY(SELECT DISTINCT recipient_id FROM notification WHERE outbox_id=$1)`, args[:1]
		}
		require.NoError(t, f.pool.QueryRow(ctx, sql, args...).Scan(&targets))
		var preview []uuid.UUID
		for _, face := range result.NotificationRecipients[channel.field] {
			preview = append(preview, face.ID)
		}
		require.ElementsMatch(t, targets, preview, channel.name)
	}
	event := vars["event"].(map[string]any)
	event["purpose"] = "user_collaboration_callout_form_response_receipt"
	narrow := f.do(t, f.admin, query, vars)
	require.Empty(t, narrow.Errors)
	require.NoError(t, json.Unmarshal(narrow.Data, &result))
	require.Len(t, result.NotificationRecipients["emailRecipients"], 1)
	require.Equal(t, submitter, result.NotificationRecipients["emailRecipients"][0].ID)
	require.Empty(t, result.NotificationRecipients["inAppRecipients"])
	require.Empty(t, result.NotificationRecipients["pushRecipients"])
	event["purpose"] = "password_changed"
	require.Equal(t, "VALIDATION", f.do(t, f.admin, query, vars).code(t))
	delete(event, "purpose")
	assertMaskedPreviewContinuation(t, f, event, operator, submitter)
	require.Equal(t, before, counts())
}

func assertMaskedPreviewContinuation(t *testing.T, f *inviteFixture, event map[string]any, operator, submitter uuid.UUID) {
	t.Helper()
	masked, visible := f.admin, submitter
	if masked.String() > visible.String() {
		masked, visible = visible, masked
	}
	// Narrow the audience grants for user faces in this fixture to leave a denied first slot.
	var rules []int64
	require.NoError(t, f.pool.QueryRow(t.Context(), `WITH narrowed AS (
 UPDATE grant_rule SET target_type=NULL,target_id=$1
 WHERE target_type='user' AND target_id IS NULL AND privilege IN ('READ','READ_META')
 AND criterion IN (SELECT id FROM criterion WHERE subject_match='audience') RETURNING id)
 SELECT ARRAY(SELECT id FROM narrowed)`, visible).Scan(&rules))
	require.Len(t, rules, 2)
	f.pool.Reset()
	f.serving.Reset() // Type-level grants are loaded on the first evaluator call per backend.
	defer func() {
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()), `UPDATE grant_rule SET target_type='user', target_id=NULL WHERE id=ANY($1)`, rules)
		require.NoError(t, err)
		f.pool.Reset()
		f.serving.Reset()
	}()
	const query = `query($event:NotificationRecipientsInput!,$after:String) {
 notificationRecipients(eventData:$event,first:1,after:$after) {
  emailRecipients{id} inAppRecipients{id} pushRecipients{id} endCursor hasNextPage
 }
}`
	var result struct {
		NotificationRecipients struct {
			EmailRecipients, InAppRecipients, PushRecipients []struct{ ID uuid.UUID }
			EndCursor                                        *string
			HasNextPage                                      bool
		}
	}
	vars := map[string]any{"event": event}
	first := f.do(t, operator, query, vars)
	require.Empty(t, first.Errors, "%+v", first.Errors)
	require.NotContains(t, string(first.Data), masked.String())
	require.NoError(t, json.Unmarshal(first.Data, &result))
	page := &result.NotificationRecipients
	require.Empty(t, page.EmailRecipients)
	require.Empty(t, page.InAppRecipients)
	require.Empty(t, page.PushRecipients)
	require.True(t, page.HasNextPage)
	require.NotNil(t, page.EndCursor)
	vars["after"] = *page.EndCursor
	require.Equal(t, "VALIDATION", f.do(t, f.admin, query, vars).code(t))
	event["purpose"] = "user_collaboration_callout_form_response_receipt"
	require.Equal(t, "VALIDATION", f.do(t, operator, query, vars).code(t))
	delete(event, "purpose")
	last := f.do(t, operator, query, vars)
	require.Empty(t, last.Errors)
	require.NotContains(t, string(last.Data), masked.String())
	require.NoError(t, json.Unmarshal(last.Data, &result))
	require.Len(t, page.EmailRecipients, 1)
	require.Equal(t, visible, page.EmailRecipients[0].ID)
	require.False(t, page.HasNextPage)
	require.Nil(t, page.EndCursor)
}
