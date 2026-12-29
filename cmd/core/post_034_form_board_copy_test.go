package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPost034FormBoardCopyOpensOnlyPrivateIntake(t *testing.T) {
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	_, err := f.pool.Exec(t.Context(), `WITH plan AS (
 INSERT INTO license_plan(name,scope) VALUES('Form board capture fixture','space') RETURNING id
), permission AS (
 INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'space-flag-save-as-template',1 FROM plan
) INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$1 FROM plan`, f.space)
	require.NoError(t, err)

	question := uuid.New()
	board, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("task_board", "Board form source", map[string]any{
		"board_framing":          "form",
		"allowed_response_types": []string{"post"},
		"response_policy": map[string]any{"read": "admins", "who": "members", "accept_new": true, "max_per_contributor": 1,
			"ordinary": map[string]any{"accept_new": true, "max_per_contributor": 2}},
		"response_defaults": map[string]any{"description": "Private introduction",
			"ordinary":  map[string]any{"description": "Card introduction"},
			"questions": []any{map[string]any{"id": question, "prompt": "Synthetic question", "type": "short_text", "required": true}}},
	}, nil))
	require.Empty(t, codes)

	answer := func(id uuid.UUID) []string {
		t.Helper()
		var q uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(),
			`SELECT (response_defaults#>>'{questions,0,id}')::uuid FROM post WHERE id=$1`, id).Scan(&q))
		input := postControlsBlueprint("form_response", "", map[string]any{"acknowledged_visibility": "admins"}, nil)
		node := input["nodes"].([]any)[0].(map[string]any)
		delete(node, "profile")
		node["attributes"] = []any{map[string]any{"type": "core.form_answers",
			"value": []any{map[string]any{"questionID": q, "text": "Synthetic answer"}}}}
		_, codes := postControlsCreate(t, f, f.member, id, input)
		return codes
	}
	card := postControlsBlueprint("text", "Ordinary card", map[string]any{}, nil)
	require.Empty(t, answer(board))
	_, codes = postControlsCreate(t, f, f.member, board, card)
	require.Empty(t, codes)
	closeChannels := func(id uuid.UUID) {
		t.Helper()
		const edit = `mutation($id:UUID!,$policy:JSON!){updatePost(id:$id,responsePolicy:$policy){node{id}}}`
		require.Empty(t, f.call(t, f.admin, edit, map[string]any{"id": id, "policy": map[string]any{
			"accept_new": false, "ordinary": map[string]any{"accept_new": false},
		}}, new(map[string]any)))
	}
	closeChannels(board)

	var captured struct {
		CreateTemplate struct {
			Node struct {
				ID   uuid.UUID
				Body struct{ ID uuid.UUID }
			}
		}
	}
	const capture = `mutation($scope:UUID!,$source:UUID!){createTemplate(scope:$scope,kind:POST,source:$source,
 about:{displayName:"Closed board form fixture"}){node{id ... on Template{body{id}}}}}`
	require.Empty(t, f.call(t, f.admin, capture, map[string]any{"scope": f.space, "source": board}, &captured))
	template := captured.CreateTemplate.Node
	closeChannels(template.Body.ID)

	var copied struct {
		CreatePost struct{ Node struct{ ID uuid.UUID } }
	}
	override := map[string]any{"root": "post", "nodes": []any{map[string]any{
		"key": "post", "profile": map[string]any{"display_name": "Copied board form"},
	}}}
	require.Empty(t, f.call(t, f.admin, postControlsCreateMutation, map[string]any{"in": map[string]any{
		"parent": f.space, "template": template.ID, "publish": true, "blueprint": override,
	}}, &copied))
	instance := copied.CreatePost.Node.ID
	var preserved bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT copy.response_policy->'accept_new'='true'
 AND original.response_policy->'accept_new'='false'
 AND definition.response_policy->'accept_new'='false'
 AND copy.response_policy - 'accept_new' = original.response_policy - 'accept_new'
 AND copy.allowed_response_types=original.allowed_response_types
 AND copy.response_defaults #- '{questions,0,id}' = original.response_defaults #- '{questions,0,id}'
 AND NOT EXISTS(SELECT FROM entity e JOIN post p USING(id) WHERE e.parent_id IN (copy.id,definition.id))
 AND (SELECT count(*) FROM entity e JOIN post p USING(id) WHERE e.parent_id=original.id)=2
 FROM post copy, post original, post definition WHERE copy.id=$1 AND original.id=$2 AND definition.id=$3`,
		instance, board, template.Body.ID).Scan(&preserved))
	require.True(t, preserved)

	require.Empty(t, answer(instance))
	require.Equal(t, []string{"FORBIDDEN"}, answer(instance))
	_, codes = postControlsCreate(t, f, f.member, instance, card)
	require.Equal(t, []string{"FORBIDDEN"}, codes)
}
