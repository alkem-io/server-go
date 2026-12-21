package main

import (
	"encoding/json"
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
	_, err = f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('boolean',true,NULL,NULL)::authz_scalar
 WHERE entity_id=$1 AND fact_id='allow_subspaces'`, f.space)
	require.NoError(t, err)
	const capture = `mutation($scope:UUID!,$kind:TemplateKind!,$source:UUID,$blueprint:JSON){createTemplate(scope:$scope,kind:$kind,source:$source,recursive:false,blueprint:$blueprint,about:{displayName:"Copied definition"}){node{id... on Template{body{id}}}}}`
	writeTemplate := func(t *testing.T, kind string, source *uuid.UUID, blueprint map[string]any) (uuid.UUID, uuid.UUID) {
		t.Helper()
		var data struct {
			CreateTemplate struct {
				Node struct {
					ID   uuid.UUID
					Body struct{ ID uuid.UUID }
				}
			}
		}
		require.Empty(t, f.call(t, f.admin, capture, map[string]any{"scope": f.space, "kind": kind, "source": source, "blueprint": blueprint}, &data))
		return data.CreateTemplate.Node.ID, data.CreateTemplate.Node.Body.ID
	}
	spaceCopies := func(t *testing.T, kind string) (uuid.UUID, uuid.UUID) {
		t.Helper()
		template, body := writeTemplate(t, "SPACE", &f.space, nil)
		const bind = `mutation($scope:UUID!,$template:UUID!){setTemplateDefault(scope:$scope,slot:"subspace_default",template:$template){template{id}}}`
		require.Empty(t, f.call(t, f.admin, bind, map[string]any{"scope": f.space, "template": template}, new(any)))
		const create = `mutation($input:CreateSpaceInput!){createSpace(input:$input){node{id}}}`
		var result struct {
			CreateSpace struct{ Node struct{ ID uuid.UUID } }
		}
		blueprint := map[string]any{"v": 1, "root": "space", "nodes": []any{map[string]any{
			"key": "space", "parent": nil, "type": "space", "profile": map[string]any{"display_name": "Default " + kind},
		}}}
		require.Empty(t, f.call(t, f.admin, create, map[string]any{"input": map[string]any{"parent": f.space, "blueprint": blueprint}}, &result))
		var origin, captured, instance uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT origin_template_id FROM space WHERE id=$1`, result.CreateSpace.Node.ID).Scan(&origin))
		require.Equal(t, template, origin)
		const post = `SELECT e.id FROM entity e JOIN post p USING(id) WHERE e.parent_id=$1 AND p.content_kind=$2`
		require.NoError(t, f.pool.QueryRow(ctx, post, body, kind).Scan(&captured))
		require.NoError(t, f.pool.QueryRow(ctx, post, result.CreateSpace.Node.ID, kind).Scan(&instance))
		return captured, instance
	}
	t.Run("Poll choices without votes", func(t *testing.T) {
		blueprint := postControlsBlueprint("poll", "Planning poll", map[string]any{}, []any{map[string]any{
			"key": "answers", "owner": "post", "type": "core.poll_option", "name": "default",
			"settings": map[string]any{"question": "When?", "allow_add": false, "deadline": "2099-01-01T00:00:00Z"},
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
		const vote = `mutation($id:UUID!,$options:[UUID!]!){vote(post:$id,options:$options){id}}`
		require.Empty(t, f.call(t, f.member, vote, map[string]any{"id": live, "options": []uuid.UUID{option}}, new(any)))
		const closePoll = `mutation($id:UUID!){setPollStatus(post:$id,event:"close"){id}}`
		require.Empty(t, f.call(t, f.admin, closePoll, map[string]any{"id": live}, new(any)))
		source, standalone := writeTemplate(t, "POST", &live, nil)
		_, duplicate := writeTemplate(t, "POST", &source, nil)
		captured, instance := spaceCopies(t, "poll")
		const react = `mutation($id:UUID!,$emoji:String){react(post:$id,emoji:$emoji){id}}`
		const participationCount = `SELECT count(*) FROM label WHERE entity_id=$1 AND actor_id IS NOT NULL`
		seen := map[uuid.UUID]bool{option: true}
		for _, body := range []uuid.UUID{standalone, duplicate, captured, instance} {
			var values []string
			var ids []uuid.UUID
			var question, allowAdd string
			var reset bool
			var votes int
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT value FROM choice WHERE choice_set_id=cs.id ORDER BY sort_order),
 ARRAY(SELECT id FROM choice WHERE choice_set_id=cs.id ORDER BY sort_order), cs.settings->>'question', cs.settings->>'allow_add',
 COALESCE(cs.settings->>'status','open')='open' AND cs.settings->>'deadline' IS NULL,
 (SELECT count(*) FROM label WHERE entity_id=$1 AND actor_id IS NOT NULL)
 FROM choice_set cs WHERE cs.owner_entity_id=$1`, body).Scan(&values, &ids, &question, &allowAdd, &reset, &votes))
			require.Equal(t, []string{"Later", "Tomorrow"}, values)
			require.Equal(t, "When?", question)
			require.Equal(t, "false", allowAdd)
			require.True(t, reset)
			require.Zero(t, votes)
			for _, id := range ids {
				require.False(t, seen[id], "every copy has new choices")
				seen[id] = true
			}
			input := map[string]any{"id": body, "options": []uuid.UUID{ids[0]}}
			if body == instance {
				require.Empty(t, f.call(t, f.admin, vote, input, new(any)))
			} else {
				require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.admin, vote, input, new(any)))
				require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.admin, react, map[string]any{"id": body, "emoji": "heart"}, new(any)))
				require.NoError(t, f.pool.QueryRow(ctx, participationCount, body).Scan(&votes))
				require.Zero(t, votes)
			}
		}
		seeded, err := f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id,actor_id)
 SELECT $1,c.id,$2 FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id WHERE cs.owner_entity_id=$1 AND c.value='Later'`, standalone, f.admin)
		require.NoError(t, err)
		require.EqualValues(t, 1, seeded.RowsAffected())
		require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.admin, vote, map[string]any{"id": standalone, "options": []uuid.UUID{}}, new(any)))
		var count int
		require.NoError(t, f.pool.QueryRow(ctx, participationCount, standalone).Scan(&count))
		require.EqualValues(t, 1, count, "withdrawing a ballot asks CONTRIBUTE")
		seeded, err = f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id,actor_id)
 SELECT $1,c.id,$2 FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id JOIN attribute_type a ON a.id=cs.attribute_type_id
 WHERE cs.owner_entity_id=platform_id() AND a.namespace='core' AND a.name='reaction' AND c.value='heart'`, standalone, f.admin)
		require.NoError(t, err)
		require.EqualValues(t, 1, seeded.RowsAffected())
		require.Empty(t, f.call(t, f.admin, react, map[string]any{"id": standalone}, new(any)))
		require.NoError(t, f.pool.QueryRow(ctx, participationCount, standalone).Scan(&count))
		require.EqualValues(t, 1, count, "a template reaction can be withdrawn; the ballot stays")
	})
	t.Run("Form definition without submissions", func(t *testing.T) {
		question, second, choice := uuid.New(), uuid.New(), uuid.New()
		blueprint := postControlsBlueprint("form", "Feedback form", map[string]any{
			"response_policy": map[string]any{"read": "all", "who": "members", "accept_new": true},
			"response_defaults": map[string]any{"title": "Feedback", "questions": []any{
				map[string]any{"id": question, "prompt": "What changed?", "type": "short_text", "required": true},
				map[string]any{"id": second, "prompt": "What next?", "type": "single_choice", "options": []any{
					map[string]any{"id": choice, "label": "Plan"}, map[string]any{"id": uuid.New(), "label": "Build"},
				}},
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
		source, standalone := writeTemplate(t, "POST", &live, nil)
		_, duplicate := writeTemplate(t, "POST", &source, nil)
		_, imported := writeTemplate(t, "POST", nil, blueprint)
		captured, instance := spaceCopies(t, "form")
		seen := map[uuid.UUID]bool{}
		var expected map[string]any
		for _, body := range []uuid.UUID{live, imported, standalone, duplicate, captured, instance} {
			var raw json.RawMessage
			var children int
			const responses = `SELECT count(*) FROM entity WHERE parent_id=$1 AND entity_type='post'`
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT response_defaults, (`+responses+`) FROM post WHERE id=$1`, body).Scan(&raw, &children))
			var definition map[string]any
			require.NoError(t, json.Unmarshal(raw, &definition))
			questions := definition["questions"].([]any)
			useID := func(field map[string]any) uuid.UUID {
				id, err := uuid.Parse(field["id"].(string))
				require.NoError(t, err)
				if body != imported {
					require.False(t, seen[id], "copied form IDs are distinct from their sources")
					seen[id] = true
				}
				delete(field, "id")
				return id
			}
			first := useID(questions[0].(map[string]any))
			useID(questions[1].(map[string]any))
			for _, option := range questions[1].(map[string]any)["options"].([]any) {
				useID(option.(map[string]any))
			}
			if body == live {
				expected = definition
				continue
			}
			require.Equal(t, expected, definition)
			require.Zero(t, children)
			node["attributes"] = []any{map[string]any{"type": "core.form_answers", "value": []any{map[string]any{"questionID": first, "text": "Good"}}}}
			_, codes := postControlsCreate(t, f, f.admin, body, response)
			if body == instance {
				require.Empty(t, codes)
			} else {
				require.Equal(t, []string{"FORBIDDEN"}, codes)
				require.NoError(t, f.pool.QueryRow(ctx, responses, body).Scan(&children))
				require.Zero(t, children)
			}
		}
	})
	t.Run("Root template keeps a sidebar per phase", func(t *testing.T) {
		_, body := writeTemplate(t, "SPACE", &f.space, nil)
		const upsert = `mutation($id:UUID!,$input:StageInput!){upsertStage(owner:$id,input:$input){id}}`
		phases := []struct{ name, item string }{{"Review", "about"}, {"Schedule", "events"}}
		for _, stage := range phases {
			require.Empty(t, f.call(t, f.admin, upsert, map[string]any{"id": body, "input": map[string]any{
				"name": stage.name, "settings": map[string]any{"sidebar": []string{stage.item}},
			}}, new(any)))
		}
		for _, stage := range phases {
			var sidebar string
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT c.settings->'sidebar'->>0 FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
 WHERE cs.owner_entity_id=$1 AND c.value=$2`, body, stage.name).Scan(&sidebar))
			require.Equal(t, stage.item, sidebar)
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
