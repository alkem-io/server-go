package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestTemplateResidueDefinitions(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	postControlsStage(t, f)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `WITH plan AS (
 INSERT INTO license_plan(name,scope) VALUES('Definition copies','space') RETURNING id
), entitlement AS (
 INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'space-flag-save-as-template',1 FROM plan
) INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$1 FROM plan`, f.space)
	require.NoError(t, err)
	const capture = `mutation($scope:UUID!,$source:UUID,$blueprint:JSON){createTemplate(scope:$scope,kind:POST,source:$source,blueprint:$blueprint,about:{displayName:"Copied definition"}){node{id... on Template{body{id}}}}}`
	writeTemplate := func(t *testing.T, source *uuid.UUID, blueprint map[string]any) (uuid.UUID, uuid.UUID) {
		t.Helper()
		var data struct {
			CreateTemplate struct {
				Node struct {
					ID   uuid.UUID
					Body struct{ ID uuid.UUID }
				}
			}
		}
		require.Empty(t, f.call(t, f.admin, capture, map[string]any{"scope": f.space, "source": source, "blueprint": blueprint}, &data))
		return data.CreateTemplate.Node.ID, data.CreateTemplate.Node.Body.ID
	}
	t.Run("Poll choices without votes", func(t *testing.T) {
		blueprint := postControlsBlueprint("poll", "Planning poll", map[string]any{}, []any{map[string]any{
			"key": "answers", "owner": "post", "type": "core.poll_option", "name": "default",
			"settings": map[string]any{"question": "When?", "allow_add": false},
			"values": []any{
				map[string]any{"key": "first", "value": "Later", "sort_order": 0, "settings": map[string]any{}},
				map[string]any{"key": "second", "value": "Tomorrow", "sort_order": 1, "settings": map[string]any{}},
			},
		}})
		live, codes := postControlsCreate(t, f, f.admin, f.space, blueprint)
		require.Empty(t, codes)
		var option uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
WHERE s.owner_entity_id=$1 AND c.value='Later'`, live).Scan(&option))
		var vote map[string]any
		require.Empty(t, f.call(t, f.member, `mutation($id:UUID!,$options:[UUID!]!){vote(post:$id,options:$options){id}}`,
			map[string]any{"id": live, "options": []uuid.UUID{option}}, &vote))
		source, _ := writeTemplate(t, &live, nil)
		_, duplicate := writeTemplate(t, &source, nil)
		_, imported := writeTemplate(t, nil, blueprint)
		for _, body := range []uuid.UUID{duplicate, imported} {
			var values []string
			var question, allowAdd string
			var votes int
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT value FROM choice WHERE choice_set_id=cs.id ORDER BY sort_order),
 cs.settings->>'question', cs.settings->>'allow_add', (SELECT count(*) FROM label WHERE entity_id=$1 AND actor_id IS NOT NULL)
 FROM choice_set cs WHERE cs.owner_entity_id=$1`, body).Scan(&values, &question, &allowAdd, &votes))
			require.Equal(t, []string{"Later", "Tomorrow"}, values)
			require.Equal(t, "When?", question)
			require.Equal(t, "false", allowAdd)
			require.Zero(t, votes)
		}
	})
	t.Run("Form definition without submissions", func(t *testing.T) {
		question := uuid.New()
		blueprint := postControlsBlueprint("form", "Feedback form", map[string]any{
			"response_policy": map[string]any{"read": "all", "who": "members", "accept_new": true},
			"response_defaults": map[string]any{"title": "Feedback", "questions": []any{
				map[string]any{"id": question, "prompt": "What changed?", "type": "short_text", "required": true},
				map[string]any{"id": uuid.New(), "prompt": "What next?", "type": "short_text", "required": false},
			}},
		}, nil)
		live, codes := postControlsCreate(t, f, f.admin, f.space, blueprint)
		require.Empty(t, codes)
		response := postControlsBlueprint("form_response", "", map[string]any{"acknowledged_visibility": "members"}, nil)
		node := response["nodes"].([]any)[0].(map[string]any)
		delete(node, "profile")
		node["attributes"] = []any{map[string]any{"type": "core.form_answers", "value": []any{map[string]any{"questionID": question, "text": "Good"}}}}
		answer, codes := postControlsCreate(t, f, f.member, live, response)
		require.Empty(t, codes)
		require.NotEqual(t, uuid.Nil, answer)
		source, _ := writeTemplate(t, &live, nil)
		_, duplicate := writeTemplate(t, &source, nil)
		_, imported := writeTemplate(t, nil, blueprint)
		for _, body := range []uuid.UUID{duplicate, imported} {
			var expected, actual string
			var children int
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT src.response_defaults::text, cp.response_defaults::text,
 (SELECT count(*) FROM entity WHERE parent_id=$1) FROM post cp CROSS JOIN post src WHERE cp.id=$1 AND src.id=$2`, body, live).
				Scan(&expected, &actual, &children))
			require.JSONEq(t, expected, actual)
			require.Zero(t, children)
		}
	})
}

func TestTemplateResidueDrafts(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	f := newDocumentFixture(t)
	files.bind(t, f.pool)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	const create = `mutation($scope:UUID!,$blueprint:JSON!){createTemplate(scope:$scope,kind:POST,blueprint:$blueprint,about:{displayName:"Draft witness"}){node{... on Template{body{id}}}}}`
	var template struct {
		CreateTemplate struct {
			Node struct{ Body struct{ ID uuid.UUID } }
		}
	}
	require.Empty(t, f.call(t, f.admin, create, map[string]any{
		"scope": f.space, "blueprint": postControlsBlueprint("text", "Editable template", map[string]any{}, nil),
	}, &template))
	body := template.CreateTemplate.Node.Body.ID
	const apply = `mutation($post:UUID!,$content:JSON!){updatePost(id:$post,content:$content){node{id}}}`
	const remove = `mutation($id:UUID!){deleteDocument(id:$id){deletedId}}`
	for _, variant := range []struct{ api, db string }{{"EXCALIDRAW", "excalidraw"}, {"RICHTEXT", "richtext"}} {
		t.Run(variant.api, func(t *testing.T) {
			source, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "displayName": "Saved source", "docType": variant.api})
			require.Empty(t, codes)
			snapshot := encodePostCopySnapshot(t, variant.db == "richtext", nil)
			original := storePostCopySnapshot(t, f, ctx, source, snapshot)
			input := map[string]any{"parent": f.space, "sourceDocument": source, "displayName": "Draft editor", "docType": variant.api,
				"draft": true, "draftPurpose": "TEMPLATE_DRAFT"}
			draft, codes := f.createDocument(t, f.admin, input)
			require.Empty(t, codes)
			var owned, expiring bool
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.parent_id=$2,d.draft_expires_at>now() FROM document d JOIN entity e USING(id) WHERE d.id=$1`,
				draft, f.space).Scan(&owned, &expiring))
			require.True(t, owned && expiring)
			args := map[string]any{"post": body, "content": map[string]any{"templateBody": map[string]any{"kind": "document"},
				"document": map[string]any{"sourceDocument": draft, "docType": variant.api}}}
			require.NotEmpty(t, f.call(t, f.outsider, apply, args, new(any)))
			require.Empty(t, f.call(t, f.admin, apply, args, new(any)))
			var copied uuid.UUID
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.id FROM entity e JOIN document d USING(id)
WHERE e.parent_id=$1 AND d.role='content' AND d.doc_type=$2 AND d.draft_expires_at IS NULL`, body, variant.db).Scan(&copied))
			require.NotEqual(t, draft, copied)
			file, data := readPostCopySnapshot(t, f, ctx, copied)
			require.NotEqual(t, original, file)
			require.Equal(t, snapshot, data)
			require.Empty(t, f.call(t, f.admin, remove, map[string]any{"id": draft}, new(any)))
			cancelled, codes := f.createDocument(t, f.admin, input)
			require.Empty(t, codes)
			require.Empty(t, f.call(t, f.admin, remove, map[string]any{"id": cancelled}, new(any)))
			kept, bytes := readPostCopySnapshot(t, f, ctx, source)
			require.Equal(t, original, kept)
			require.Equal(t, snapshot, bytes)
		})
	}
}
