package main

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPost034OrderedAdmissionOverHTTP(t *testing.T) {
	f := documentFixtureWithSQLStats(t, true)
	postControlsStage(t, f)
	choices := []string{"post", "whiteboard", "link", "memo", "collabora_document"}

	for mask := range 1 << len(choices) {
		list := make([]string, 0, len(choices))
		// Rotate the sequence so successful decoding witnesses different first choices.
		for offset := range choices {
			i := (offset + mask) % len(choices)
			if mask&(1<<i) != 0 {
				list = append(list, choices[i])
			}
		}
		name := fmt.Sprintf("Ordered ordinary admission %02d", mask)
		id, codes := postControlsCreate(t, f, f.admin, f.space,
			postControlsBlueprint("text", name, map[string]any{"allowed_response_types": list}, nil))
		require.Empty(t, codes, name)
		var stored []string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT allowed_response_types FROM post WHERE id=$1`, id).Scan(&stored))
		require.Equal(t, list, stored, name)
	}
}

func TestPost034FormAndOrdinaryCapacityOverHTTP(t *testing.T) {
	f := documentFixtureWithSQLStats(t, true)
	postControlsStage(t, f)
	for _, tc := range []struct {
		kind       string
		replyFirst bool
	}{
		{"form", true},
		{"form", false},
		{"task_board", true},
		{"task_board", false},
	} {
		t.Run(fmt.Sprintf("%s/replyFirst=%t", tc.kind, tc.replyFirst), func(t *testing.T) {
			q := uuid.New()
			data := map[string]any{
				"allowed_response_types": []string{"post"},
				"response_defaults": map[string]any{
					"description": "Private form introduction",
					"ordinary":    map[string]any{"display_name": "Ordinary reply", "description": "Ordinary reply introduction"},
					"questions":   []any{map[string]any{"id": q, "prompt": "Synthetic question", "type": "short_text", "required": true}},
				},
				"response_policy": map[string]any{
					"read": "admins", "who": "members", "accept_new": true,
					"ordinary": map[string]any{"who": "members", "accept_new": true, "max_per_contributor": 1},
				},
			}
			if tc.kind == "task_board" {
				data["board_framing"] = "form"
			}
			input := postControlsBlueprint(tc.kind, fmt.Sprintf("Two channels %s %t", tc.kind, tc.replyFirst), data, nil)
			_, codes := postControlsCreate(t, f, f.member, f.space, input)
			require.Equal(t, []string{"FORBIDDEN"}, codes)
			form, codes := postControlsCreate(t, f, f.admin, f.space, input)
			require.Empty(t, codes)

			const editDefaults = `mutation($id:UUID!,$defaults:JSON!){updatePost(id:$id,responseDefaults:$defaults){node{id}}}`
			var edited map[string]any
			require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, editDefaults, map[string]any{
				"id": form, "defaults": map[string]any{"ordinary": map[string]any{"unknown": "invalid"}},
			}, &edited))
			require.Empty(t, f.call(t, f.admin, editDefaults, map[string]any{
				"id": form, "defaults": map[string]any{"ordinary": map[string]any{"description": "Revised reply introduction"}},
			}, &edited))

			submission := postControlsBlueprint("form_response", "", map[string]any{"acknowledged_visibility": "admins"}, nil)
			node := submission["nodes"].([]any)[0].(map[string]any)
			delete(node, "profile")
			node["attributes"] = []any{map[string]any{"type": "core.form_answers",
				"value": []any{map[string]any{"questionID": q, "text": "Synthetic answer"}}}}
			reply := postControlsBlueprint("text", "", map[string]any{}, nil)
			reply["nodes"].([]any)[0].(map[string]any)["profile"] = map[string]any{}
			first, second := submission, reply
			if tc.replyFirst {
				first, second = reply, submission
			}
			_, codes = postControlsCreate(t, f, f.member, form, first)
			require.Empty(t, codes)
			_, codes = postControlsCreate(t, f, f.member, form, second)
			require.Empty(t, codes)
			_, codes = postControlsCreate(t, f, f.member, form, submission)
			require.Equal(t, []string{"FORBIDDEN"}, codes)
			_, codes = postControlsCreate(t, f, f.member, form,
				postControlsBlueprint("text", "Another ordinary reply", map[string]any{}, nil))
			require.Equal(t, []string{"FORBIDDEN"}, codes)

			const ordinaryOrder = `query($id:UUID!){post(id:$id){responses(channel:ORDINARY){edges{node{id sortOrder}}}}}`
			var visible struct {
				Post struct {
					Responses struct {
						Edges []struct {
							Node struct {
								ID        uuid.UUID
								SortOrder int
							}
						}
					}
				}
			}
			require.Empty(t, f.call(t, f.member, ordinaryOrder, map[string]any{"id": form}, &visible))
			require.Len(t, visible.Post.Responses.Edges, 1)
			firstReply := visible.Post.Responses.Edges[0].Node
			require.Equal(t, -1, firstReply.SortOrder)
			var ordinary, answers, stagedAnswers int
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT
 count(*) FILTER (WHERE p.content_kind='text'),
 count(*) FILTER (WHERE p.content_kind='form_response'),
 count(*) FILTER (WHERE p.content_kind='form_response' AND p.stage_id IS NOT NULL)
 FROM entity e JOIN post p USING(id) WHERE e.parent_id=$1`, form).Scan(&ordinary, &answers, &stagedAnswers))
			require.Equal(t, 1, ordinary)
			require.Equal(t, 1, answers)
			require.Zero(t, stagedAnswers)
			var separateDefaults bool
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT EXISTS (
 SELECT FROM entity e JOIN post p ON p.id=e.id JOIN profile pr ON pr.entity_id=e.id
 WHERE e.parent_id=$1 AND p.content_kind='text' AND pr.display_name='Ordinary reply' AND pr.description='Revised reply introduction'
 ) AND (SELECT response_defaults->>'description'='Private form introduction' FROM post WHERE id=$1)`, form).Scan(&separateDefaults))
			require.True(t, separateDefaults)
			if tc.kind == "form" && !tc.replyFirst {
				target, codes := postControlsCreate(t, f, f.admin, f.space,
					postControlsBlueprint("form", "Move target with a private answer", data, nil))
				require.Empty(t, codes)
				answer, codes := postControlsCreate(t, f, f.member, target, submission)
				require.Empty(t, codes)
				_, err := f.pool.Exec(t.Context(), `UPDATE post SET sort_order=17 WHERE id=$1`, answer)
				require.NoError(t, err)
				var moved json.RawMessage
				require.Empty(t, f.call(t, f.admin, transferPost, map[string]any{"id": firstReply.ID, "space": target}, &moved))
				require.Empty(t, f.call(t, f.member, ordinaryOrder, map[string]any{"id": target}, &visible))
				require.Len(t, visible.Post.Responses.Edges, 1)
				require.Equal(t, firstReply.ID, visible.Post.Responses.Edges[0].Node.ID)
				require.Zero(t, visible.Post.Responses.Edges[0].Node.SortOrder)
			}
		})
	}
}

func TestPost034PreservesLegacyDocumentPositionsOverHTTP(t *testing.T) {
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	for _, test := range []struct {
		name                         string
		types, allowed, restrictions []string
	}{
		{"interleaved", []string{"office_sheet", "excalidraw", "office_text", "richtext"},
			[]string{"collabora_document", "whiteboard", "collabora_document", "memo"}, []string{"office_sheet", "office_text"}},
		{"old chooser first", []string{"excalidraw", "office_sheet", "richtext", "office_text"},
			[]string{"whiteboard", "collabora_document", "memo", "collabora_document"}, []string{"office_sheet", "office_text"}},
		{"full Office", []string{"office_text", "office_sheet", "office_slides", "office_drawing", "pdf"},
			[]string{"collabora_document", "collabora_document", "collabora_document", "collabora_document", "collabora_document"}, []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			id, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", test.name, map[string]any{
				"response_kind": "document", "response_policy": map[string]any{"allowed_document_types": test.types},
			}, nil))
			require.Empty(t, codes)
			var allowed, restrictions []string
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT allowed_response_types,
 ARRAY(SELECT jsonb_array_elements_text(response_policy->'allowed_document_types'))
 FROM post WHERE id=$1`, id).Scan(&allowed, &restrictions))
			require.Equal(t, test.allowed, allowed)
			require.Equal(t, test.restrictions, restrictions)

			type post struct {
				ID             uuid.UUID
				ResponseKind   string
				ResponsePolicy struct {
					Allowed []string `json:"allowed_document_types"`
				}
			}
			var views struct {
				Post, Node post
				SpacePosts struct{ Edges []struct{ Node post } }
			}
			const fields = `id responseKind responsePolicy`
			const read = `query($post:UUID!,$space:UUID!){
 post(id:$post){` + fields + `}
 node(id:$post){... on Post{` + fields + `}}
 spacePosts(space:$space,responseKinds:["document"]){edges{node{` + fields + `}}}
}`
			require.Empty(t, f.call(t, f.admin, read, map[string]any{"post": id, "space": f.space}, &views))
			require.Equal(t, test.types, views.Post.ResponsePolicy.Allowed)
			require.Equal(t, views.Post, views.Node)
			require.Equal(t, "document", views.Post.ResponseKind)
			for _, edge := range views.SpacePosts.Edges {
				if edge.Node.ID == id {
					require.Equal(t, views.Post, edge.Node)
					return
				}
			}
			t.Fatal("document response family missing from feed")
		})
	}
}

func TestPost034AdmissionCodesOverHTTP(t *testing.T) {
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	text := postControlsBlueprint("text", "Reply", map[string]any{}, nil)
	var data map[string]any
	for _, tc := range []struct {
		selected []string
		code     string
	}{
		{[]string{}, "AKP01"},
		{[]string{"link"}, "AKP02"},
	} {
		parent, codes := postControlsCreate(t, f, f.admin, f.space,
			postControlsBlueprint("text", tc.code+" parent", map[string]any{"allowed_response_types": tc.selected}, nil))
		require.Empty(t, codes)
		response := f.graphql(t, t.Context(), f.admin, postControlsCreateMutation,
			map[string]any{"in": map[string]any{"parent": parent, "blueprint": text}})
		require.Contains(t, response.Body.String(), tc.code)
		if len(tc.selected) != 0 {
			response = f.graphql(t, t.Context(), f.admin,
				`mutation($id:UUID!){updatePost(id:$id,responsePolicy:{allowed_response_types:["post"]}){node{id}}}`,
				map[string]any{"id": parent})
			require.Contains(t, response.Body.String(), "AKP04")
			require.Empty(t, f.call(t, f.admin,
				`mutation($id:UUID!){updatePost(id:$id,responsePolicy:{accept_new:false}){node{id}}}`, map[string]any{"id": parent}, &data))
			var allowed []string
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT allowed_response_types FROM post WHERE id=$1`, parent).Scan(&allowed))
			require.Equal(t, tc.selected, allowed)
		}
	}
	invalid := postControlsBlueprint("text", "Invalid subtype declaration", map[string]any{
		"response_kind": "document", "response_policy": map[string]any{"allowed_document_types": []string{"not-a-doc-type"}},
	}, nil)
	response := f.graphql(t, t.Context(), f.admin, postControlsCreateMutation,
		map[string]any{"in": map[string]any{"parent": f.space, "blueprint": invalid}})
	require.Contains(t, response.Body.String(), "AKP03")
	whiteboards, codes := postControlsCreate(t, f, f.admin, f.space,
		postControlsBlueprint("text", "Whiteboards only", map[string]any{"allowed_response_types": []string{"whiteboard"}}, nil))
	require.Empty(t, codes)
	blueprint := postControlsBlueprint("document", "Document response", map[string]any{}, nil)
	document := map[string]any{"doc_type": "richtext", "engine": "yjs", "role": "content", "has_content": false}
	blueprint["nodes"] = append(blueprint["nodes"].([]any), map[string]any{
		"key": "document", "parent": "post", "type": "document", "data": document,
		"profile": map[string]any{"display_name": "Response document"}, "attributes": []any{},
	})
	response = f.graphql(t, t.Context(), f.admin, postControlsCreateMutation,
		map[string]any{"in": map[string]any{"parent": whiteboards, "blueprint": blueprint}})
	require.Contains(t, response.Body.String(), "AKP03")
	document["doc_type"] = "excalidraw"
	_, codes = postControlsCreate(t, f, f.admin, whiteboards, blueprint)
	require.Empty(t, codes)
	var responses int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE entity_type='post' AND parent_id=$1`, whiteboards).Scan(&responses))
	require.Equal(t, 1, responses)
}

func TestPost034ReparentUsesDestinationAdmissionAndColumns(t *testing.T) {
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	collection := func(kind, name string, allowed ...string) uuid.UUID {
		t.Helper()
		id, codes := postControlsCreate(t, f, f.admin, f.space,
			postControlsBlueprint(kind, name, map[string]any{"allowed_response_types": allowed}, nil))
		require.Empty(t, codes)
		return id
	}
	source := collection("text", "Ordinary collection", "link", "post")
	first := collection("task_board", "First text board", "post")
	second := collection("task_board", "Second text board", "post")
	incompatible := collection("text", "Link only", "link")
	card, codes := postControlsCreate(t, f, f.member, source, postControlsBlueprint("text", "Retained card", map[string]any{}, nil))
	require.Empty(t, codes)
	const move = `mutation($id:UUID!,$parent:UUID!){movePost(id:$id,parent:$parent){post{id}}}`
	for _, destination := range []uuid.UUID{first, second, source} {
		var result struct {
			MovePost struct{ Post struct{ ID uuid.UUID } }
		}
		require.Empty(t, f.call(t, f.admin, move, map[string]any{"id": card, "parent": destination}, &result))
		require.Equal(t, card, result.MovePost.Post.ID)
		var parent uuid.UUID
		var stage *uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT e.parent_id,p.stage_id FROM entity e JOIN post p ON p.id=e.id WHERE e.id=$1`, card).Scan(&parent, &stage))
		require.Equal(t, destination, parent)
		if destination == source {
			require.Nil(t, stage)
		} else {
			var owner uuid.UUID
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT cs.owner_entity_id FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id WHERE c.id=$1`, stage).Scan(&owner))
			require.Equal(t, destination, owner)
		}
	}
	reply := f.graphql(t, t.Context(), f.admin, move, map[string]any{"id": card, "parent": incompatible})
	require.Contains(t, reply.Body.String(), "AKP02")
	var retained uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT parent_id FROM entity WHERE id=$1`, card).Scan(&retained))
	require.Equal(t, source, retained)
}

func TestPost034CopiesTemplateWithItsOrderedLegacyPolicy(t *testing.T) {
	for _, test := range []struct {
		name                   string
		types, allowed, stored []string
	}{
		{"narrower interleaved",
			[]string{"office_sheet", "excalidraw", "office_text", "richtext"},
			[]string{"collabora_document", "whiteboard", "collabora_document", "memo"},
			[]string{"office_sheet", "office_text"}},
		{"full Office with explicit PDF first",
			[]string{"pdf", "office_text", "office_sheet", "office_slides", "office_drawing"},
			[]string{"collabora_document", "collabora_document", "collabora_document", "collabora_document", "collabora_document"},
			[]string{"pdf", "office_text", "office_sheet", "office_slides", "office_drawing"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkPost034TemplatePolicyRoundTrip(t, test.types, test.allowed, test.stored)
		})
	}
}

func checkPost034TemplatePolicyRoundTrip(t *testing.T, types, expected, office []string) {
	t.Helper()
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	_, err := f.pool.Exec(t.Context(), `WITH plan AS (
 INSERT INTO license_plan(name,scope) VALUES('Subtype template','space') RETURNING id
), permission AS (
 INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'space-flag-save-as-template',1 FROM plan
) INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$1 FROM plan`, f.space)
	require.NoError(t, err)
	id, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Subtype template", map[string]any{
		"response_kind": "document", "response_policy": map[string]any{"allowed_document_types": types},
	}, nil))
	require.Empty(t, codes)
	type post struct {
		ResponseKind         string
		AllowedResponseTypes []string
		ResponsePolicy       json.RawMessage
	}
	var captured struct {
		CreateTemplate struct {
			Node struct {
				ID   uuid.UUID
				Body post
			}
		}
	}
	const fields = `responseKind allowedResponseTypes responsePolicy`
	const capture = `mutation($scope:UUID!,$source:UUID!){
 createTemplate(scope:$scope,kind:POST,source:$source,about:{displayName:"Round trip subtypes"}){
  node{id ... on Template{body{... on Post{` + fields + `}}}}
 }}
`
	require.Empty(t, f.call(t, f.admin, capture, map[string]any{"scope": f.space, "source": id}, &captured))
	tmpl := captured.CreateTemplate.Node
	require.Equal(t, expected, tmpl.Body.AllowedResponseTypes)
	patch := map[string]any{
		"root": "post",
		"nodes": []any{map[string]any{"key": "post", "profile": map[string]any{"display_name": "Subtype copy"}, "data": map[string]any{
			"response_kind":          tmpl.Body.ResponseKind,
			"allowed_response_types": tmpl.Body.AllowedResponseTypes,
			"response_policy":        tmpl.Body.ResponsePolicy,
		}}},
	}
	var created struct {
		CreatePost struct{ Node struct{ ID uuid.UUID } }
	}
	require.Empty(t, f.call(t, f.admin, postControlsCreateMutation, map[string]any{
		"in": map[string]any{"parent": f.space, "template": tmpl.ID, "blueprint": patch},
	}, &created))
	copyID := created.CreatePost.Node.ID
	var allowed, stored []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT allowed_response_types,
 ARRAY(SELECT jsonb_array_elements_text(response_policy->'allowed_document_types'))
 FROM post WHERE id=$1`, copyID).Scan(&allowed, &stored))
	require.Equal(t, expected, allowed)
	require.Equal(t, office, stored)
	var copied struct{ Post post }
	require.Empty(t, f.call(t, f.admin, `query($id:UUID!){post(id:$id){`+fields+`}}`, map[string]any{"id": copyID}, &copied))
	require.Equal(t, expected, copied.Post.AllowedResponseTypes)
	var before, after struct {
		Allowed json.RawMessage `json:"allowed_document_types"`
	}
	require.NoError(t, json.Unmarshal(tmpl.Body.ResponsePolicy, &before))
	require.NoError(t, json.Unmarshal(copied.Post.ResponsePolicy, &after))
	want, err := json.Marshal(types)
	require.NoError(t, err)
	require.Equal(t, json.RawMessage(want), before.Allowed)
	require.Equal(t, before.Allowed, after.Allowed)
}

func TestPost034RejectsContradictoryTypedDocumentPolicy(t *testing.T) {
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	var before int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE parent_id=$1 AND entity_type='post'`,
		f.space).Scan(&before))
	for _, test := range []struct {
		token    string
		subtypes []string
	}{
		{"whiteboard", []string{"office_text"}},
		{"collabora_document", []string{"excalidraw", "office_text"}},
	} {
		t.Run(test.token, func(t *testing.T) {
			blueprint := postControlsBlueprint("text", "Contradictory document policy", map[string]any{
				"allowed_response_types": []string{test.token},
				"response_policy":        map[string]any{"allowed_document_types": test.subtypes},
			}, nil)
			result := f.graphql(t, t.Context(), f.admin, postControlsCreateMutation, map[string]any{
				"in": map[string]any{"parent": f.space, "blueprint": blueprint},
			})
			require.Contains(t, result.Body.String(), "AKP03")
			var after int
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE parent_id=$1 AND entity_type='post'`,
				f.space).Scan(&after))
			require.Equal(t, before, after)
		})
	}
}
