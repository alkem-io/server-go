package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCoreTemplatePostEditsAreAtomicOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	postControlsStage(t, f)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `WITH plan AS (
 INSERT INTO license_plan(name,scope) VALUES('Template post edits','space') RETURNING id
), entitlement AS (
 INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'space-flag-save-as-template',1 FROM plan
) INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$1 FROM plan`, f.space)
	require.NoError(t, err)
	live, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Original title",
		map[string]any{"response_kind": "text", "response_policy": map[string]any{"who": "members", "accept_new": true}}, nil))
	require.Empty(t, codes)
	const capture = `mutation($scope:UUID!,$source:UUID!){createTemplate(scope:$scope,kind:POST,source:$source,about:{displayName:"Captured"}){node{id... on Template{body{id}}}}}`
	var created struct {
		CreateTemplate struct {
			Node struct {
				ID   uuid.UUID
				Body struct{ ID uuid.UUID }
			}
		}
	}
	require.Empty(t, f.call(t, f.admin, capture, map[string]any{"scope": f.space, "source": live}, &created))
	body := created.CreateTemplate.Node.Body.ID
	require.NotEqual(t, uuid.Nil, body)
	const write = `mutation($id:UUID!,$content:JSON!,$title:String!,$defaults:JSON){updatePost(id:$id,content:$content,about:{displayName:$title},responseDefaults:$defaults){node{id}}}`
	edit := func(id uuid.UUID, carrier map[string]any, defaults map[string]any) []string {
		t.Helper()
		var result map[string]any
		return f.call(t, f.admin, write, map[string]any{"id": id, "title": "Edited title", "content": map[string]any{"templateBody": carrier}, "defaults": defaults}, &result)
	}
	inspect := func(id uuid.UUID, wantTitle, wantKind string) {
		t.Helper()
		var name, kind string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT pr.display_name,p.content_kind FROM post p JOIN profile pr ON pr.entity_id=p.id WHERE p.id=$1`, id).Scan(&name, &kind))
		require.Equal(t, wantTitle, name)
		require.Equal(t, wantKind, kind)
	}
	choice := func(key, value string, order int) map[string]any {
		return map[string]any{"key": key, "value": value, "sort_order": order, "settings": map[string]any{}}
	}
	poll := map[string]any{"settings": map[string]any{"question": "Which option?", "allow_add": false}, "values": []map[string]any{choice("a", "First", 0)}}
	carrier := map[string]any{"kind": "poll", "poll": poll, "links": []map[string]any{{"uri": "https://example.test/guide", "title": "Guide"}}}
	require.Equal(t, []string{"VALIDATION"}, edit(live, carrier, nil))
	require.Equal(t, []string{"VALIDATION"}, edit(body, carrier, nil))
	inspect(live, "Original title", "text")
	inspect(body, "Original title", "text")
	const ordinary = `mutation($id:UUID!){updatePost(id:$id,commentsEnabled:false){node{id}}}`
	for _, id := range []uuid.UUID{live, body} {
		trace := f.tracePostMutation(t, ordinary, map[string]any{"id": id}, nil)
		require.Equal(t, 1, trace.statements["UpdatePostFields"].Calls)
		require.NotContains(t, trace.statements, "SetTemplatePostKinds")
	}
	sameKind := map[string]any{"templateBody": map[string]any{"responses": map[string]any{
		"kind": "text", "policy": map[string]any{"who": "admins", "accept_new": true},
	}}}
	trace := f.tracePostMutation(t, write, map[string]any{"id": body, "title": "Original title", "content": sameKind}, nil)
	require.NotContains(t, trace.statements, "SetTemplatePostKinds")
	var saved struct {
		Node struct {
			ResponseKind   string
			ResponsePolicy map[string]any
		}
	}
	require.Empty(t, f.call(t, f.admin, `query($id:UUID!){node(id:$id){... on Post{responseKind responsePolicy}}}`,
		map[string]any{"id": body}, &saved))
	require.Equal(t, "text", saved.Node.ResponseKind)
	require.Equal(t, "admins", saved.Node.ResponsePolicy["who"])
	require.Equal(t, true, saved.Node.ResponsePolicy["accept_new"])
	poll["values"] = []map[string]any{choice("a", "First", 0), choice("b", "Second", 1)}
	trace = f.tracePostMutation(t, write, map[string]any{"id": body, "title": "Edited title",
		"content": map[string]any{"templateBody": carrier}}, nil)
	require.Equal(t, 1, trace.statements["PostWriteState"].Calls, "kind and authorization share the existing write-state read")
	require.Equal(t, 1, trace.statements["SetTemplatePostKinds"].Calls)
	inspect(body, "Edited title", "poll")
	var options []string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(c.value ORDER BY c.sort_order) FROM choice c JOIN choice_set s ON s.id=c.choice_set_id WHERE s.owner_entity_id=$1`, body).Scan(&options))
	require.Equal(t, []string{"First", "Second"}, options)
	var address string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT uri FROM link WHERE owner_entity_id=$1`, body).Scan(&address))
	require.Equal(t, "https://example.test/guide", address)
	t.Run("Form definition and response kind", func(t *testing.T) {
		question := uuid.New()
		definition := map[string]any{"title": "Feedback", "questions": []any{
			map[string]any{"id": question, "prompt": "What changed?", "type": "short_text", "required": true},
		}}
		form := map[string]any{"kind": "form", "responses": map[string]any{
			"kind": "form_response", "policy": map[string]any{"read": "admins", "accept_new": true},
		}}
		require.Equal(t, []string{"VALIDATION"}, edit(body, form, nil), "a new form requires its definition")
		require.Empty(t, edit(body, form, definition), "the template has no answers to preserve")
		inspect(body, "Edited title", "form")
		const readForm = `SELECT p.allowed_response_types,p.response_defaults->'questions'->0->>'prompt',(f.value).string_value,p.response_defaults::text
 FROM post p JOIN entity_fact f ON f.entity_id=p.id AND f.fact_id='response_readers' WHERE p.id=$1`
		var allowedResponseTypes []string
		var prompt, readers, savedDefaults string
		require.NoError(t, f.pool.QueryRow(ctx, readForm, body).Scan(&allowedResponseTypes, &prompt, &readers, &savedDefaults))
		require.Empty(t, allowedResponseTypes)
		require.Equal(t, "What changed?", prompt)
		require.Equal(t, "admin", readers)
		form["responses"] = map[string]any{"kind": "form_response", "policy": map[string]any{"read": "all", "accept_new": true}}
		require.Empty(t, edit(body, form, nil), "a policy-only edit keeps the form definition")
		var after string
		require.NoError(t, f.pool.QueryRow(ctx, readForm, body).Scan(&allowedResponseTypes, &prompt, &readers, &after))
		require.Equal(t, savedDefaults, after)
		require.Equal(t, "member", readers)
	})
	t.Run("ordered gallery and attached references", func(t *testing.T) {
		first := f.uploaded(t, f.space, f.admin, "image/png", "First gallery image")
		second := f.uploaded(t, f.space, f.admin, "image/png", "Second gallery image")
		var result map[string]any
		for _, id := range []uuid.UUID{first, second} {
			require.Empty(t, f.call(t, f.admin, attachFileDocument, map[string]any{
				"owner": f.space, "file": id, "destination": "attachment", "name": "Gallery upload",
			}, &result))
		}
		gallery := func(firstID uuid.UUID) map[string]any {
			return map[string]any{"kind": "gallery", "gallery": []map[string]any{{"file": firstID, "alt": "Second"}, {"file": first, "alt": "First"}},
				"links": []map[string]any{
					{"uri": "/api/files/" + first.String(), "title": "Attachment", "file": first},
					{"uri": "/api/files/" + first.String(), "title": "Next", "file": first},
				},
				"responses": map[string]any{"kind": nil, "policy": map[string]any{}}}
		}
		require.NotEmpty(t, edit(body, gallery(uuid.New()), nil), "a missing gallery file refuses the whole edit")
		inspect(body, "Edited title", "form")
		trace := f.tracePostMutation(t, write, map[string]any{"id": body, "title": "Edited title",
			"content": map[string]any{"templateBody": gallery(second)}}, nil)
		require.Equal(t, 1, trace.statements["CreateUserLink"].Calls)
		require.Equal(t, 1, trace.statements["SetGalleryItem"].Calls)
		require.Equal(t, 3, trace.statements["ReferenceAdmittedFiles"].Calls, "the two distinct link occurrences and the gallery own their files")
		inspect(body, "Edited title", "gallery")
		var ordered []string
		var readers bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT alt FROM gallery_item WHERE owner_entity_id=$1 ORDER BY sort_order),
 EXISTS(SELECT FROM entity_fact WHERE entity_id=$1 AND fact_id='response_readers')`, body).Scan(&ordered, &readers))
		require.Equal(t, []string{"Second", "First"}, ordered)
		require.False(t, readers)
		var uses int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(l.title ORDER BY l.sort_order),count(DISTINCT f.id)
 FROM link l JOIN file f ON f.id=l.file_id AND f.owner_entity_id=l.owner_entity_id
 JOIN file source ON source.id=$2 AND source.content_hash=f.content_hash WHERE l.owner_entity_id=$1`, body, first).Scan(&ordered, &uses))
		require.Equal(t, []string{"Attachment", "Next"}, ordered)
		require.Equal(t, 2, uses, "each reference to the external file keeps a distinct occurrence")
	})
}

// A template's content is authored, not answered: its editor, a member and Platform Support (admitted as admin by the
// Space) hold no CONTRIBUTE on a post of any kind inside a Space template or a post template, nor Support on the Space
// template's Space, while members and Support contribute to the live Space and its callouts and events of every kind.
func TestTemplateContentTakesNoContributionOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `WITH plan AS (
 INSERT INTO license_plan(name,scope) VALUES('Template contribution','space') RETURNING id
), entitlement AS (
 INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'space-flag-save-as-template',1 FROM plan
) INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$1 FROM plan`, f.space)
	require.NoError(t, err)
	support, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('boolean',true,NULL,NULL)::authz_scalar
 WHERE entity_id=$1 AND fact_id='allow_platform_support_as_admin'`, f.space)
	require.NoError(t, err)
	require.EqualValues(t, 1, support.RowsAffected())
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'support')`, f.outsider)
	require.NoError(t, err)
	var created struct {
		CreateTemplate struct {
			Node struct{ Body struct{ ID uuid.UUID } }
		}
	}
	require.Empty(t, f.call(t, f.admin, `mutation($scope:UUID!,$source:UUID!){createTemplate(scope:$scope,kind:SPACE,source:$source,
 recursive:false,about:{displayName:"Captured Space"}){node{... on Template{body{id}}}}}`, map[string]any{"scope": f.space, "source": f.space}, &created))
	var postTemplate uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `WITH e AS (SELECT create_entity_with_profile('template',$1,NULL,'Post template',p_created_by=>$2) AS id)
 INSERT INTO template(id,kind) SELECT id,'post' FROM e RETURNING id`, f.space, f.admin).Scan(&postTemplate))
	post := func(parent uuid.UUID, kind, response string) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `WITH p AS (
 INSERT INTO post(id,content_kind,allowed_response_types,response_policy,published_at,published_by,starts_on)
 SELECT create_entity_with_profile('post',$1,NULL,$2,p_created_by=>$4),$2::authz_entity_kind,
  CASE $3 WHEN 'text' THEN ARRAY['post'] WHEN 'document' THEN ARRAY['whiteboard']
   WHEN 'task' THEN ARRAY['task'] WHEN 'link' THEN ARRAY['link'] ELSE '{}'::text[] END,
  CASE WHEN $3='document' THEN '{"allowed_document_types":["excalidraw"]}' ELSE '{}' END::jsonb,
  now(),$4,CASE WHEN $2='event' THEN current_date END RETURNING id,content_kind
 ), framing AS (
 INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT id,'post','board_framing',ROW('string',NULL,NULL,'text')::authz_scalar FROM p WHERE content_kind='task_board'
 ) SELECT id FROM p`, parent, kind, response, f.admin).Scan(&id), kind)
		return id
	}
	privileges := func(actor, node uuid.UUID) []string {
		var read struct {
			Node struct{ Can struct{ Privileges []string } }
		}
		codes := f.call(t, actor, `query($id:UUID!){node(id:$id){... on Post{can{privileges}} ... on Space{can{privileges}}}}`,
			map[string]any{"id": node}, &read)
		for _, code := range codes {
			require.Contains(t, []string{"NOT_FOUND", "FORBIDDEN"}, code)
		}
		return read.Node.Can.Privileges
	}
	cohorts := map[string]uuid.UUID{"editor": f.admin, "member": f.member, "support": f.outsider}
	hosts := map[string]string{"task": "task_board", "form_response": "form"}
	rows, err := f.pool.Query(ctx, `SELECT kind::text,role::text FROM post_kind ORDER BY kind`)
	require.NoError(t, err)
	type kind struct{ name, role string }
	var kinds []kind
	for rows.Next() {
		var k kind
		require.NoError(t, rows.Scan(&k.name, &k.role))
		kinds = append(kinds, k)
	}
	require.NoError(t, rows.Err())
	for scope, parent := range map[string]uuid.UUID{"live": f.space, "space template": created.CreateTemplate.Node.Body.ID, "post template": postTemplate} {
		for _, k := range kinds {
			var content, response uuid.UUID
			if k.role != "response" {
				content = post(parent, k.name, "")
			}
			if k.role != "content" {
				host := hosts[k.name]
				if host == "" {
					host = "text"
				}
				response = post(post(parent, host, k.name), k.name, "")
			}
			for name, actor := range cohorts {
				if scope == "live" {
					if content != uuid.Nil && name != "editor" {
						require.Contains(t, privileges(actor, content), "CONTRIBUTE", "%s %s %s", scope, k.name, name)
					}
					continue
				}
				for _, id := range []uuid.UUID{content, response} {
					if id != uuid.Nil {
						require.NotContains(t, privileges(actor, id), "CONTRIBUTE", "%s %s %s", scope, k.name, name)
					}
				}
			}
		}
	}
	require.Contains(t, privileges(f.outsider, f.space), "CONTRIBUTE", "support on the live Space")
	require.NotContains(t, privileges(f.outsider, created.CreateTemplate.Node.Body.ID), "CONTRIBUTE", "support on the Space template's Space")
}

func TestCoreClearingPostFramingReleasesOnlyUnusedFilesOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	postControlsStage(t, f)
	ctx := t.Context()
	post, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("gallery", "Gallery", map[string]any{}, nil))
	require.Empty(t, codes)
	for i, name := range []string{"Gallery only", "Also inline", "Another gallery-only file"} {
		file := f.uploaded(t, f.space, f.admin, "image/png", name)
		var result map[string]any
		require.Empty(t, f.call(t, f.admin, attachFileDocument, map[string]any{
			"owner": post, "file": file, "destination": "gallery", "name": name, "sort": i, "ratio": 1,
		}, &result))
	}
	var files []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(file_id ORDER BY sort_order)
 FROM gallery_item WHERE owner_entity_id=$1`, post).Scan(&files))
	require.Len(t, files, 3)
	unused, inline := []uuid.UUID{files[0], files[2]}, files[1]
	var hashes [][]byte
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(content_hash) FROM file WHERE id=ANY($1)`, unused).Scan(&hashes))
	// Imported text may already mention the same occurrence as a gallery item.
	_, err := f.pool.Exec(ctx, `UPDATE profile SET description=$2,updated_at=now() WHERE entity_id=$1`, post, "/api/files/"+inline.String())
	require.NoError(t, err)

	trace := f.tracePostMutation(t, `mutation($id:UUID!){updatePost(id:$id,content:{clearFraming:true}){node{id}}}`,
		map[string]any{"id": post}, nil)
	require.Equal(t, 1, trace.statements["OwnerTexts"].Calls)
	require.Equal(t, 1, trace.statements["ReleaseOwnerFile"].Calls)
	var retained *uuid.UUID
	var left, blobs int
	var description, framing string
	var gallery int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM file WHERE id=ANY($2)),
 (SELECT count(*) FROM blob WHERE content_hash=ANY($4) AND committed),
 (SELECT owner_entity_id FROM file WHERE id=$3),p.description,c.content_kind,
 (SELECT count(*) FROM gallery_item WHERE owner_entity_id=$1)
 FROM profile p JOIN post c ON c.id=p.entity_id WHERE p.entity_id=$1`, post, unused, inline, hashes).
		Scan(&left, &blobs, &retained, &description, &framing, &gallery))
	require.Zero(t, left, "the gallery-only files' rows go with their last use")
	require.Equal(t, 2, blobs, "their blobs stay")
	require.Equal(t, &post, retained, "the saved text still owns its inline file")
	require.Equal(t, "/api/files/"+inline.String(), description)
	require.Equal(t, "text", framing)
	require.Zero(t, gallery)
}

// A template's post is authored, not answered: its editor keeps UPDATE but holds no CONTRIBUTE there, so respond, react
// and vote are false on the template's body card and on the post read, while a live post keeps all three.
func TestTemplatePostEditorAuthorsWithoutContributingOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	_, err := f.pool.Exec(t.Context(), `WITH plan AS (
 INSERT INTO license_plan(name,scope) VALUES('Template post authoring','space') RETURNING id
), entitlement AS (
 INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'space-flag-save-as-template',1 FROM plan
) INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$1 FROM plan`, f.space)
	require.NoError(t, err)
	live, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Live",
		map[string]any{"response_kind": "text", "response_policy": map[string]any{"who": "members", "accept_new": true}}, nil))
	require.Empty(t, codes)
	var created struct {
		CreateTemplate struct{ Node struct{ ID uuid.UUID } }
	}
	require.Empty(t, f.call(t, f.admin, `mutation($scope:UUID!,$source:UUID!){createTemplate(scope:$scope,kind:POST,source:$source,
 about:{displayName:"Captured"}){node{id}}}`, map[string]any{"scope": f.space, "source": live}, &created))
	type can struct{ Update, Respond, React, Vote bool }
	type post struct {
		ID  uuid.UUID
		Can struct {
			can
			Privileges []string
		}
	}
	const fields = `... on Post{id can{update respond react vote privileges}}`
	var read struct {
		Live     post
		Template struct{ Body post }
	}
	require.Empty(t, f.call(t, f.admin, `query($live:UUID!,$template:UUID!){live:node(id:$live){`+fields+`}
 template:node(id:$template){... on Template{body{`+fields+`}}}}`, map[string]any{"live": live, "template": created.CreateTemplate.Node.ID}, &read))
	require.Equal(t, can{true, true, true, true}, read.Live.Can.can)
	require.Contains(t, read.Live.Can.Privileges, "CONTRIBUTE")
	require.Equal(t, can{Update: true}, read.Template.Body.Can.can, "the template's body card")
	require.NotContains(t, read.Template.Body.Can.Privileges, "CONTRIBUTE")
	var body struct{ Post post }
	require.Empty(t, f.call(t, f.admin, `query($id:UUID!){post(id:$id){`+fields+`}}`, map[string]any{"id": read.Template.Body.ID}, &body))
	require.Equal(t, can{Update: true}, body.Post.Can.can, "the template's post read")
	require.NotContains(t, body.Post.Can.Privileges, "CONTRIBUTE")

	// The privilege refuses responding, voting and reacting on a template's post, while its editor still adds options to
	// an allow-add template poll, as the client's template save does; a live post admits all of them.
	ctx := t.Context()
	respond := func(parent uuid.UUID) []string {
		_, codes := postControlsCreate(t, f, f.admin, parent, postControlsBlueprint("text", "Response", map[string]any{}, nil))
		return codes
	}
	require.Equal(t, []string{"FORBIDDEN"}, respond(read.Template.Body.ID))
	require.Empty(t, respond(live))
	poll, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("poll", "Poll", map[string]any{}, []any{map[string]any{
		"key": "answers", "owner": "post", "type": "core.poll_option", "name": "default",
		"settings": map[string]any{"question": "When?", "allow_add": true},
		"values": []any{map[string]any{"key": "first", "value": "Later", "sort_order": 0, "settings": map[string]any{}},
			map[string]any{"key": "second", "value": "Tomorrow", "sort_order": 1, "settings": map[string]any{}}},
	}}))
	require.Empty(t, codes)
	var captured struct {
		CreateTemplate struct {
			Node struct{ Body struct{ ID uuid.UUID } }
		}
	}
	require.Empty(t, f.call(t, f.admin, `mutation($scope:UUID!,$source:UUID!){createTemplate(scope:$scope,kind:POST,source:$source,
 about:{displayName:"Captured poll"}){node{... on Template{body{id}}}}}`, map[string]any{"scope": f.space, "source": poll}, &captured))
	templatePoll := captured.CreateTemplate.Node.Body.ID
	option := func(post uuid.UUID) (id uuid.UUID, allowAdd string) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT c.id,s.settings->>'allow_add' FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
 WHERE s.owner_entity_id=$1 AND c.value='Later'`, post).Scan(&id, &allowAdd))
		return id, allowAdd
	}
	templateOption, allowAdd := option(templatePoll)
	require.Equal(t, "true", allowAdd)
	liveOption, _ := option(poll)
	const vote = `mutation($id:UUID!,$options:[UUID!]!){vote(post:$id,options:$options){id}}`
	const react = `mutation($id:UUID!,$emoji:String){react(post:$id,emoji:$emoji){id}}`
	const add = `mutation($id:UUID!){addPollOption(post:$id,value:"Third"){id}}`
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.admin, vote, map[string]any{"id": templatePoll, "options": []uuid.UUID{templateOption}}, new(any)))
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.admin, react, map[string]any{"id": templatePoll, "emoji": "heart"}, new(any)))
	require.Empty(t, f.call(t, f.admin, add, map[string]any{"id": templatePoll}, new(any)), "the template's editor adds an option")
	require.Empty(t, f.call(t, f.admin, vote, map[string]any{"id": poll, "options": []uuid.UUID{liveOption}}, new(any)))
	require.Empty(t, f.call(t, f.admin, react, map[string]any{"id": poll, "emoji": "heart"}, new(any)))

	// A live ballot's owner who keeps READ but holds no CONTRIBUTE neither casts nor withdraws a ballot.
	_, err = f.pool.Exec(ctx, `WITH reader AS (INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'spaces-reader'))
 INSERT INTO label(entity_id,value_id,actor_id) VALUES($2,$3,$1)`, f.outsider, poll, liveOption)
	require.NoError(t, err)
	var reader struct{ Post post }
	require.Empty(t, f.call(t, f.outsider, `query($id:UUID!){post(id:$id){`+fields+`}}`, map[string]any{"id": poll}, &reader))
	require.Contains(t, reader.Post.Can.Privileges, "READ")
	require.NotContains(t, reader.Post.Can.Privileges, "CONTRIBUTE")
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, vote, map[string]any{"id": poll, "options": []uuid.UUID{liveOption}}, new(any)))
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, vote, map[string]any{"id": poll, "options": []uuid.UUID{}}, new(any)))
	var ballots int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM label WHERE entity_id=$1 AND actor_id=$2`, poll, f.outsider).Scan(&ballots))
	require.EqualValues(t, 1, ballots, "the ballot stays")
}
