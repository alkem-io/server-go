package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestFormBoardReadersAreIndependentOfSelectionOverHTTP(t *testing.T) {
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	board, codes := postControlsCreate(t, f, f.admin, f.space,
		postControlsBlueprint("task_board", "Form board reader policy", map[string]any{
			"board_framing": "form", "allowed_response_types": []string{"task"},
			"response_defaults": map[string]any{"questions": []any{map[string]any{
				"id": uuid.New(), "prompt": "What should we improve?", "type": "short_text", "required": true,
			}}},
			"response_policy": map[string]any{"read": "admins", "accept_new": true,
				"ordinary": map[string]any{"accept_new": false}},
		}, nil))
	require.Empty(t, codes)

	for _, shape := range []struct {
		name, selection string
		id              uuid.UUID
	}{
		{"post-policy", `post(id:$id){id responsePolicy}`, board},
		{"post-with-framing", `post(id:$id){id responsePolicy content{... on TaskBoardContent{framingKind}}}`, board},
		{"node-policy", `node(id:$id){... on Post{id responsePolicy}}`, board},
		{"manual-feed", `spacePosts(space:$id){edges{node{id responsePolicy}}}`, f.space},
		{"filtered-feed", `spacePosts(space:$id,kinds:["task_board"]){edges{node{id responsePolicy}}}`, f.space},
		{"submission-family-feed", `spacePosts(space:$id,responseKinds:["form_response"]){edges{node{id responsePolicy}}}`, f.space},
	} {
		t.Run(shape.name, func(t *testing.T) {
			type face struct {
				ID             uuid.UUID
				ResponsePolicy struct {
					Read      string
					AcceptNew *bool `json:"accept_new"`
					Ordinary  struct {
						AcceptNew *bool `json:"accept_new"`
					}
				}
			}
			var got struct {
				Post, Node face
				SpacePosts struct{ Edges []struct{ Node face } }
			}
			query := "query($id:UUID!){" + shape.selection + "}"
			require.Empty(t, f.call(t, f.member, query, map[string]any{"id": shape.id}, &got))
			selected := got.Post
			if got.Node.ID == board {
				selected = got.Node
			}
			for _, edge := range got.SpacePosts.Edges {
				if edge.Node.ID == board {
					selected = edge.Node
				}
			}
			require.Equal(t, board, selected.ID)
			require.Equal(t, "admins", selected.ResponsePolicy.Read)
			require.Equal(t, new(true), selected.ResponsePolicy.AcceptNew)
			require.Equal(t, new(false), selected.ResponsePolicy.Ordinary.AcceptNew)
		})
	}
}
