package main

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPost034CapturesBoardFramingAndCopiesOnlyItsDefinition(t *testing.T) {
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	_, err := f.pool.Exec(t.Context(), `WITH plan AS (
 INSERT INTO license_plan(name,scope) VALUES('Board capture fixture','space') RETURNING id
), entitlement AS (
 INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'space-flag-save-as-template',1 FROM plan
) INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$1 FROM plan`, f.space)
	require.NoError(t, err)
	board, codes := postControlsCreate(t, f, f.admin, f.space, post034PollBoard("Board source"))
	require.Empty(t, codes)
	_, codes = postControlsCreate(t, f, f.admin, board, postControlsBlueprint("task", "Do not copy this card", map[string]any{}, nil))
	require.Empty(t, codes)
	var option uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
 WHERE cs.owner_entity_id=$1 AND c.value='First'`, board).Scan(&option))
	var written map[string]any
	require.Empty(t, f.call(t, f.member, `mutation($id:UUID!,$option:UUID!){vote(post:$id,options:[$option]){id}}`,
		map[string]any{"id": board, "option": option}, &written))
	var template struct {
		CreateTemplate struct {
			Node struct {
				ID   uuid.UUID
				Body struct{ ID uuid.UUID }
			}
		}
	}
	const capture = `mutation($scope:UUID!,$source:UUID!){createTemplate(scope:$scope,kind:POST,source:$source,
 about:{displayName:"Poll board definition"}){node{id ... on Template{body{id}}}}}`
	require.Empty(t, f.call(t, f.admin, capture, map[string]any{"scope": f.space, "source": board}, &template))
	seen := map[uuid.UUID]bool{option: true}
	for copyNumber := range 2 {
		var result struct {
			CreatePost struct{ Node struct{ ID uuid.UUID } }
		}
		override := map[string]any{"root": "post", "nodes": []any{map[string]any{"key": "post",
			"profile": map[string]any{"display_name": fmt.Sprintf("Copied board %d", copyNumber)}}}}
		input := map[string]any{"parent": f.space, "template": template.CreateTemplate.Node.ID, "blueprint": override}
		require.Empty(t, f.call(t, f.admin, postControlsCreateMutation, map[string]any{"in": input}, &result))
		copyID := result.CreatePost.Node.ID
		var frame string
		var types []string
		var stages, choices, cards, votes int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (fact.value).string_value,p.allowed_response_types,
 (SELECT count(*) FROM choice_set cs JOIN choice c ON c.choice_set_id=cs.id JOIN attribute_type a ON a.id=cs.attribute_type_id WHERE cs.owner_entity_id=p.id AND a.name='stage'),
 (SELECT count(*) FROM choice_set cs JOIN choice c ON c.choice_set_id=cs.id JOIN attribute_type a ON a.id=cs.attribute_type_id WHERE cs.owner_entity_id=p.id AND a.name='poll_option'),
 (SELECT count(*) FROM entity e JOIN post child ON child.id=e.id WHERE e.parent_id=p.id),
 (SELECT count(*) FROM label l WHERE l.entity_id=p.id AND l.actor_id IS NOT NULL)
 FROM post p JOIN entity_fact fact ON fact.entity_id=p.id AND fact.fact_id='board_framing' WHERE p.id=$1`,
			copyID).Scan(&frame, &types, &stages, &choices, &cards, &votes))
		require.Equal(t, "poll", frame)
		require.Equal(t, []string{"task"}, types)
		require.Equal(t, 3, stages)
		require.Equal(t, 2, choices)
		require.Zero(t, cards)
		require.Zero(t, votes)
		var fresh uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
 WHERE cs.owner_entity_id=$1 AND c.value='First'`, copyID).Scan(&fresh))
		require.False(t, seen[fresh])
		seen[fresh] = true
	}
	body := template.CreateTemplate.Node.Body.ID
	const edit = `mutation($id:UUID!){
 updatePost(id:$id,content:{board_framing:"gallery"},responsePolicy:{allowed_response_types:["post"]}){node{id}}
}`
	require.Empty(t, f.call(t, f.admin, edit, map[string]any{"id": body}, &written))
	var frame string
	var admission []string
	var columns, polls int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (fact.value).string_value,p.allowed_response_types,
 (SELECT count(*) FROM choice_set cs JOIN choice c ON c.choice_set_id=cs.id JOIN attribute_type a ON a.id=cs.attribute_type_id WHERE cs.owner_entity_id=p.id AND a.name='stage'),
 (SELECT count(*) FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id WHERE cs.owner_entity_id=p.id AND a.name='poll_option')
 FROM post p JOIN entity_fact fact ON fact.entity_id=p.id AND fact.fact_id='board_framing' WHERE p.id=$1`,
		body).Scan(&frame, &admission, &columns, &polls))
	require.Equal(t, "gallery", frame)
	require.Equal(t, []string{"post"}, admission)
	require.Equal(t, 3, columns)
	require.Zero(t, polls)
}
