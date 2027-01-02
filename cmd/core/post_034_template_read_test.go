package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCorePost34ReadsCapturedBoardDefinitions(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	_, err := f.pool.Exec(t.Context(), `WITH plan AS (
 INSERT INTO license_plan(name,scope) VALUES('Capture framed board','space') RETURNING id
), entitlement AS (
 INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'space-flag-save-as-template',1 FROM plan
) INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$1 FROM plan`, f.space)
	require.NoError(t, err)
	blue := postControlsBlueprint("task_board", "Board with guide", map[string]any{
		"board_framing": "cta", "allowed_response_types": []string{"task"},
	}, nil)
	blue["links"] = []any{map[string]any{"owner": "post", "role": "cta", "uri": "https://example.test/guide", "title": "Guide"}}
	source, codes := postControlsCreate(t, f, f.admin, f.space, blue)
	require.Empty(t, codes)
	_, codes = postControlsCreate(t, f, f.member, source, postControlsBlueprint("task", "Live card", map[string]any{}, nil))
	require.Empty(t, codes)

	const shape = `id allowedResponseTypes content{... on TaskBoardContent{
  framingKind framing{... on LinkContent{link{uri}}} columns{id} tasks{id}
 }}`
	type board struct {
		ID                   uuid.UUID
		AllowedResponseTypes []string
		Content              struct {
			FramingKind    string
			Framing        struct{ Link struct{ URI string } }
			Columns, Tasks []struct{ ID uuid.UUID }
		}
	}
	var original struct{ Post board }
	require.Empty(t, f.call(t, f.admin, `query($id:UUID!){post(id:$id){`+shape+`}}`, map[string]any{"id": source}, &original))
	require.Len(t, original.Post.Content.Tasks, 1)
	var captured struct {
		CreateTemplate struct{ Node struct{ ID uuid.UUID } }
	}
	require.Empty(t, f.call(t, f.admin, `mutation($scope:UUID!,$source:UUID!){
 createTemplate(scope:$scope,kind:POST,source:$source,about:{displayName:"Board template"}){node{id}}
 }`, map[string]any{"scope": f.space, "source": source}, &captured))
	template := captured.CreateTemplate.Node.ID
	require.NotEqual(t, uuid.Nil, template)
	readTemplate := func() board {
		t.Helper()
		var got struct{ Node struct{ Body board } }
		require.Empty(t, f.call(t, f.admin, `query($id:UUID!){node(id:$id){... on Template{body{... on Post{`+shape+`}}}}}`,
			map[string]any{"id": template}, &got))
		return got.Node.Body
	}
	seen := map[uuid.UUID]bool{}
	for _, col := range original.Post.Content.Columns {
		seen[col.ID] = true
	}
	verify := func(got board) {
		t.Helper()
		require.NotEqual(t, uuid.Nil, got.ID)
		require.Equal(t, []string{"task"}, got.AllowedResponseTypes)
		require.Equal(t, "cta", got.Content.FramingKind)
		require.Equal(t, "https://example.test/guide", got.Content.Framing.Link.URI)
		require.Empty(t, got.Content.Tasks)
		require.Len(t, got.Content.Columns, len(original.Post.Content.Columns))
		for _, col := range got.Content.Columns {
			require.NotEqual(t, uuid.Nil, col.ID)
			require.False(t, seen[col.ID], "each definition and instance owns its columns")
			seen[col.ID] = true
		}
	}
	verify(readTemplate())
	var refresh struct {
		UpdateTemplate struct{ Node struct{ ID uuid.UUID } }
	}
	require.Empty(t, f.call(t, f.admin,
		`mutation($id:UUID!,$source:UUID!){updateTemplate(input:{id:$id,source:$source}){node{id}}}`,
		map[string]any{"id": template, "source": source}, &refresh))
	verify(readTemplate())
	for range 2 {
		var instance struct{ CreatePost struct{ Node board } }
		require.Empty(t, f.call(t, f.admin, `mutation($in:CreatePostInput!){createPost(input:$in){node{... on Post{`+shape+`}}}}`,
			map[string]any{"in": map[string]any{"parent": f.space, "template": template, "blueprint": map[string]any{
				"root": "post", "nodes": []any{map[string]any{"key": "post", "parent": nil, "profile": map[string]any{"display_name": "Copy of board"}}},
			}}}, &instance))
		verify(instance.CreatePost.Node)
	}
}
