package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Legacy Callout.activity counts contributions when the callout allows them, otherwise comments
// (S:callout.service.ts:971-978). Natively that is Post.responseCount (READ per response) or Post.room.messageCount
// (room READ). No field is added and neither count changes.

type countedPost struct {
	ResponseCount *int
	Room          *struct{ MessageCount int }
	Content       *struct{ ResponseCount *int }
}

// countRead reads one post as the reader and returns it with the request's statement count.
func countRead(t *testing.T, f *documentFixture, reader, post uuid.UUID, fields string) (countedPost, int) {
	t.Helper()
	response := f.graphql(t, t.Context(), reader, `query($id:UUID!){node(id:$id){id ... on Post{`+fields+`}}}`, map[string]any{"id": post})
	var answer struct {
		Data struct {
			Node *struct {
				ID uuid.UUID
				countedPost
			}
		}
		Errors     []json.RawMessage
		Extensions struct{ SQLQueries int }
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer), response.Body.String())
	require.Empty(t, answer.Errors, response.Body.String())
	require.NotNil(t, answer.Data.Node, "the reader may READ the post: %s", response.Body.String())
	require.Positive(t, answer.Extensions.SQLQueries, response.Body.String())
	return answer.Data.Node.countedPost, answer.Extensions.SQLQueries
}

// countPost inserts a published post under parent, as the import leaves one.
func countPost(t *testing.T, f *documentFixture, parent, author uuid.UUID, content string, response *string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,allowed_response_types,response_defaults,published_at,published_by)
	 SELECT create_entity_with_profile('post',$1,NULL,'Counted post',NULL,NULL,$2),$3::text::authz_entity_kind,CASE $4::text WHEN 'text' THEN ARRAY['post'] ELSE '{}'::text[] END,
	  CASE WHEN $3='form' THEN '{"questions":[{"question":"Why?"}]}'::jsonb END,now(),$2 RETURNING id`,
		parent, author, content, response).Scan(&id))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	 VALUES($1,'post','draft_filter',ROW('string',NULL,NULL,'published')::authz_scalar)
	 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, id)
	require.NoError(t, err)
	return id
}

// countOutsiderReads lets the outsider READ the post through a non-cascading grant, which its children do not inherit.
func countOutsiderReads(t *testing.T, f *documentFixture, post uuid.UUID) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
	 SELECT (SELECT max(id)+1 FROM grant_rule),$1,c.id,'READ',false FROM criterion c
	 WHERE c.subject_match='audience' AND c.audience='registered' AND c.condition IS NULL ORDER BY c.id LIMIT 1`, post)
	require.NoError(t, err)
}

// countDestination is a second space of the admin's account with its stage, and the platform roles a
// cross-space transfer needs (post_transfer_http_test.go:126-197).
func countDestination(t *testing.T, f *documentFixture) uuid.UUID {
	t.Helper()
	var destination uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),NULL,'Count target',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, f.admin).Scan(&destination))
	dest := *f
	dest.space = destination
	postControlsStage(t, &dest)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role)
	 VALUES($1,platform_id(),'resource-admin'),($1,platform_id(),'users-admin') ON CONFLICT DO NOTHING`, f.admin)
	require.NoError(t, err)
	return destination
}

// countMove moves the post through the mounted movePost: to another parent (a cross-space transfer) or stage.
func countMove(t *testing.T, f *documentFixture, post uuid.UUID, argument string, to uuid.UUID) {
	t.Helper()
	var moved struct {
		MovePost struct{ Post struct{ ID uuid.UUID } }
	}
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$to:UUID!){movePost(id:$id,`+argument+`:$to){post{id}}}`,
		map[string]any{"id": post, "to": to}, &moved))
	require.Equal(t, post, moved.MovePost.Post.ID)
	var parent uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT CASE WHEN $2='parent' THEN e.parent_id ELSE p.stage_id END
	 FROM entity e JOIN post p ON p.id=e.id WHERE e.id=$1`, post, argument).Scan(&parent))
	require.Equal(t, to, parent)
}

// Branch A (S:callout.service.ts:972-975): the post takes responses, so its count is responseCount over the
// responses the reader may READ (post_read.sql:141-142,293-295), in the post's own statement.
func TestPostActivityCountContributionsOverHTTP(t *testing.T) {
	t.Parallel()
	f := documentFixtureWithSQLStats(t, true)
	stage := postControlsStage(t, f)
	text := "text"
	callout := countPost(t, f, f.space, f.admin, "text", &text)
	countPost(t, f, callout, f.member, "text", nil)
	countPost(t, f, callout, f.outsider, "text", nil) // the outsider may READ its own response only (creator rule)
	countOutsiderReads(t, f, callout)
	check := func(t *testing.T, readers map[uuid.UUID]int) {
		t.Helper()
		for reader, want := range readers {
			counted, _ := countRead(t, f, reader, callout, "responseCount")
			require.Equal(t, want, *counted.ResponseCount)
		}
		_, plain := countRead(t, f, f.outsider, callout, "responseKind")
		_, counted := countRead(t, f, f.outsider, callout, "responseKind responseCount")
		require.Equal(t, plain, counted, "the count is read in the post's own statement")
	}
	check(t, map[uuid.UUID]int{f.admin: 2, f.member: 2, f.outsider: 1})
	countMove(t, f, callout, "stage", stage)
	check(t, map[uuid.UUID]int{f.admin: 2, f.member: 2, f.outsider: 1})
	// The transfer takes both responses along. The member, no member of the destination, keeps the post's own
	// registered READ grant and its own response only, as the outsider does.
	countMove(t, f, callout, "parent", countDestination(t, f))
	check(t, map[uuid.UUID]int{f.admin: 2, f.member: 1, f.outsider: 1})
}

// Branch B (S:callout.service.ts:976-977): the post takes no contributions (NULL or form_response), so its count is
// the comment room's stored messageCount behind room READ; a reader without room READ sees room null (resolver/posts.go:509-514).
func TestPostActivityCountCommentsOverHTTP(t *testing.T) {
	t.Parallel()
	f := documentFixtureWithSQLStats(t, true)
	stage := postControlsStage(t, f)
	subject := uuid.New() // the admin's sign-in, as create_user_graph binds it
	_, err := f.pool.Exec(t.Context(), `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at) VALUES($1,'kratos',$2,'bound',now())`,
		f.admin, subject.String())
	require.NoError(t, err)
	stack := newMatrixMediaStack(t, f.pool, matrixMediaStackPrincipals{
		"uploader": {Subject: subject, RequesterID: f.admin, EffectiveID: f.admin, DeviceID: "RF4T-COUNT"},
	})
	destination := countDestination(t, f)
	formResponse := "form_response"
	for _, c := range []struct {
		name, content string
		response      *string
		move          string // a form is never transferred (FORM_TRANSFER_NOT_ALLOWED, post_transfer_http_test.go:217-218)
	}{{"no contributions", "text", nil, "parent"}, {"form", "form", &formResponse, "stage"}} {
		t.Run(c.name, func(t *testing.T) {
			post := countPost(t, f, f.space, f.admin, c.content, c.response)
			var room uuid.UUID
			require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO room(id,kind)
			 VALUES(create_entity_with_profile('room',$1,NULL,'Comments',p_created_by=>$2),'comments') RETURNING id`, post, f.admin).Scan(&room))
			if c.response != nil { // members read the form's responses (read_rules_levels_test.go:1845)
				countPost(t, f, post, f.member, "form_response", nil)
				_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
				 VALUES($1,'post','response_readers',ROW('string',NULL,NULL,'member')::authz_scalar)`, post)
				require.NoError(t, err)
			}
			events := make([]string, 0, 3)
			for i := range 3 {
				events = append(events, stack.send(t, room, fmt.Sprintf("count-%s-%d", room, i), []byte(`{"msgtype":"m.text","body":"comment"}`), http.StatusOK))
			}
			stack.redact(t, room, events[0], "count-redact-"+room.String())
			countOutsiderReads(t, f, post)
			check := func(t *testing.T, roomReaders, postOnly []uuid.UUID) {
				t.Helper()
				for _, reader := range roomReaders {
					counted, _ := countRead(t, f, reader, post, "room{messageCount}")
					require.NotNil(t, counted.Room)
					require.Equal(t, 2, counted.Room.MessageCount, "three sent, one redacted")
				}
				for _, reader := range postOnly {
					counted, _ := countRead(t, f, reader, post, "room{messageCount}")
					require.Nil(t, counted.Room, "READ on the post without READ on its room")
				}
				_, plain := countRead(t, f, f.admin, post, "commentsEnabled")
				_, selected := countRead(t, f, f.admin, post, "commentsEnabled room{messageCount}")
				require.Equal(t, plain, selected, "the room's counter is read in the post's own statement")
				if c.response != nil { // the form's own responses stay a separate count
					counted, _ := countRead(t, f, f.admin, post, "content{... on FormContent{responseCount}}")
					require.Equal(t, 1, *counted.Content.ResponseCount)
				}
			}
			check(t, []uuid.UUID{f.admin, f.member}, []uuid.UUID{f.outsider})
			to := map[string]uuid.UUID{"parent": destination, "stage": stage}[c.move]
			countMove(t, f, post, c.move, to)
			if c.move == "parent" { // the member, no member of the destination, keeps only the post's own grant
				check(t, []uuid.UUID{f.admin}, []uuid.UUID{f.member, f.outsider})
			} else {
				check(t, []uuid.UUID{f.admin, f.member}, []uuid.UUID{f.outsider})
			}
		})
	}
}
