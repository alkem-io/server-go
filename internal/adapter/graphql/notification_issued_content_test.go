package graphql_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestIssuedContentNotifications(t *testing.T) {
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
	timedFact := pump("activity.calendar.event.created.v1", timed, event)
	assertIssuedNotice(t, ctx, f, timedFact, "space_community_calendar_events", member, "New event scheduled in Invite space",
		"1 December 2026 at 13:00 (CET) - 1 December 2026 at 14:00 (CET)")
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
	assertIssuedNotice(t, ctx, f, formFact, "space_admin_collaboration_callout_form_response_received", f.admin,
		`Invite space - New Form response to "Notice form"`, "Notice form")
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
