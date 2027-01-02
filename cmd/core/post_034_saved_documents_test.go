package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCorePost34ReadsOldDocuments(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	board, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("task_board", "Portable text board",
		map[string]any{"allowed_response_types": []string{"post"}}, nil))
	require.Empty(t, codes)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO post(id,content_kind,stage_id)
 SELECT create_entity_with_profile('post',$1,NULL,'Text card',p_created_by=>$2),'text',c.id
 FROM choice c JOIN choice_set s ON s.id=c.choice_set_id WHERE s.owner_entity_id=$1 AND c.value='To Do'`, board, f.admin)
	require.NoError(t, err)
	document, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Subtype fixture",
		map[string]any{"response_kind": "document", "response_policy": map[string]any{
			"allowed_document_types": []string{"office_sheet", "excalidraw", "office_text", "richtext"},
		}}, nil))
	require.Empty(t, codes)

	var old struct {
		SpacePosts struct {
			Edges []struct {
				Node struct {
					ID      uuid.UUID
					Content struct{ Columns, Tasks []struct{ ID uuid.UUID } }
				}
			}
		}
	}
	// The reviewed, shipped ReadBoards operation.
	require.Empty(t, f.call(t, f.admin, `query ReadBoards($space:UUID!,$after:String){
  spacePosts(space:$space,kinds:["task_board"],after:$after){
   edges{node{id content{... on TaskBoardContent{columns{id} tasks{id}}}}}
   pageInfo{endCursor hasNextPage}
  }
 }`, map[string]any{"space": f.space}, &old))
	require.Len(t, old.SpacePosts.Edges, 1)
	require.Equal(t, board, old.SpacePosts.Edges[0].Node.ID)
	require.Len(t, old.SpacePosts.Edges[0].Node.Content.Columns, 3)
	require.Len(t, old.SpacePosts.Edges[0].Node.Content.Tasks, 1)

	var filtered struct {
		SpacePosts struct {
			Edges []struct {
				Node struct {
					ID                   uuid.UUID
					ResponseKind         string
					AllowedResponseTypes []string
				}
			}
		}
	}
	require.Empty(t, f.call(t, f.admin, `query($space:UUID!){
  spacePosts(space:$space,responseKinds:["document"]){edges{node{id responseKind allowedResponseTypes}}}
 }`, map[string]any{"space": f.space}, &filtered))
	require.Len(t, filtered.SpacePosts.Edges, 1)
	body := filtered.SpacePosts.Edges[0].Node
	require.Equal(t, document, body.ID)
	require.Equal(t, "document", body.ResponseKind)
	require.Equal(t, []string{"collabora_document", "whiteboard", "collabora_document", "memo"}, body.AllowedResponseTypes)

	const familyQuery = `query($space:UUID!,$families:[String!]){
  spacePosts(space:$space,responseKinds:$families){edges{node{id}}}
 }`
	for _, test := range []struct {
		name     string
		families []string
		ids      []uuid.UUID
	}{
		{"mixed families", []string{"text", "document", "document"}, []uuid.UUID{board, document}},
		{"unrelated valid kind", []string{"event"}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			var result struct {
				SpacePosts struct {
					Edges []struct{ Node struct{ ID uuid.UUID } }
				}
			}
			require.Empty(t, f.call(t, f.admin, familyQuery, map[string]any{"space": f.space, "families": test.families}, &result))
			ids := make([]uuid.UUID, 0, len(result.SpacePosts.Edges))
			for _, edge := range result.SpacePosts.Edges {
				ids = append(ids, edge.Node.ID)
			}
			require.ElementsMatch(t, test.ids, ids)
		})
	}
}
