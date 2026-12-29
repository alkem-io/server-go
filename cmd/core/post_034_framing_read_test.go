package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCorePost34ServesEveryBoardFraming(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	type framingCase struct {
		kind, arm, docType string
	}
	cases := []framingCase{
		{"text", "", ""},
		{"cta", "LinkContent", ""},
		{"gallery", "GalleryContent", ""},
		{"poll", "PollContent", ""},
		{"contributors", "ContributorsContent", ""},
		{"spaces", "SpacesContent", ""},
		{"form", "FormContent", ""},
		{"document", "DocumentContent", "excalidraw"},
		{"document", "DocumentContent", "richtext"},
		{"document", "DocumentContent", "office_text"},
	}
	expected := map[uuid.UUID]framingCase{}
	for _, sample := range cases {
		var board uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,allowed_response_types,settings,response_defaults)
   VALUES(create_entity_with_profile('post',$1,NULL,'Framed board',p_created_by=>$2),
   'task_board',ARRAY['task'],CASE WHEN $3='contributors' THEN '{"types":["user"]}'::jsonb ELSE '{}'::jsonb END,
   CASE WHEN $3='form' THEN '{"questions":[]}'::jsonb ELSE NULL END) RETURNING id`, f.space, f.admin, sample.kind).Scan(&board))
		_, err := f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
   VALUES ($1,'post','board_framing',ROW('string',NULL,NULL,$2)::authz_scalar)`, board, sample.kind)
		require.NoError(t, err)
		switch sample.kind {
		case "cta":
			_, err = f.pool.Exec(ctx, `INSERT INTO link(owner_entity_id,role,uri)
    SELECT $1,id,'https://example.test/guide' FROM attribute_type WHERE namespace='core.link_role' AND name='cta'`, board)
		case "document":
			_, err = f.pool.Exec(ctx, `INSERT INTO document(id,doc_type,role)
    SELECT create_entity_with_profile('document',$1,NULL,'Framing document',p_created_by=>$2,p_doc_type=>$3),
    $3::authz_entity_kind,'content'`, board, f.admin, sample.docType)
		case "poll":
			_, err = f.pool.Exec(ctx, `WITH options AS (
    INSERT INTO choice_set(attribute_type_id,owner_entity_id,settings)
    SELECT id,$1,'{"question":"Which?"}' FROM attribute_type WHERE namespace='core' AND name='poll_option' RETURNING id
   ) INSERT INTO choice(choice_set_id,value,sort_order,created_by) SELECT id,'One',0,$2 FROM options`, board, f.admin)
		}
		require.NoError(t, err)
		expected[board] = sample
	}
	const shape = `id contentKind content{... on TaskBoardContent{
  framingKind framing{__typename ... on DocumentContent{document{id docType}}}
 }}`
	type row struct {
		ID          uuid.UUID
		ContentKind string
		Content     struct {
			FramingKind string
			Framing     *struct {
				Type     string `json:"__typename"`
				Document struct {
					ID      uuid.UUID
					DocType string
				}
			}
		}
	}
	for _, operation := range []string{
		`query($space:UUID!){posts:spacePosts(space:$space,kinds:["task_board"]){edges{node{` + shape + `}}}}`,
		`query($space:UUID!){posts:subtree(root:$space,maxDepth:1,types:["post"],kinds:["task_board"],kindTypes:["post"]){
    edges{node{... on Post{` + shape + `}}}
  }}`,
	} {
		var got struct {
			Posts struct{ Edges []struct{ Node row } }
		}
		require.Empty(t, f.call(t, f.admin, operation, map[string]any{"space": f.space}, &got))
		require.Len(t, got.Posts.Edges, len(cases))
		for _, edge := range got.Posts.Edges {
			actual := edge.Node
			want, present := expected[actual.ID]
			require.True(t, present)
			require.Equal(t, "task_board", actual.ContentKind)
			require.Equal(t, want.kind, actual.Content.FramingKind)
			if want.arm == "" {
				require.Nil(t, actual.Content.Framing)
				continue
			}
			require.NotNil(t, actual.Content.Framing)
			require.Equal(t, want.arm, actual.Content.Framing.Type)
			if want.docType != "" {
				require.Equal(t, strings.ToUpper(want.docType), actual.Content.Framing.Document.DocType)
			}
		}
	}
	// In this isolated registry, the board keeps its READ and the document has no inherited READ.
	var documentBoard uuid.UUID
	for id, want := range expected {
		if want.docType == "excalidraw" {
			documentBoard = id
			break
		}
	}
	const ownerFields = `id allowedResponseTypes content{... on TaskBoardContent{framingKind framing{__typename}}}`
	var denied json.RawMessage
	require.Empty(t, f.call(t, f.outsider, `query($id:UUID!){
		postID:post(id:$id){id}
		nodeID:node(id:$id){id}
		post(id:$id){`+ownerFields+`}
		node(id:$id){... on Post{`+ownerFields+`}}
	}`, map[string]any{"id": documentBoard}, &denied))
	require.JSONEq(t, `{"postID":null,"nodeID":null,"post":null,"node":null}`, string(denied))

	// If concurrent writes populated the same slot, both read roots agree on the first document.
	_, err := f.pool.Exec(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Second framing',p_created_by=>$2,p_doc_type=>'richtext'),
 'richtext','content'`, documentBoard, f.admin)
	require.NoError(t, err)
	var first uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.id FROM entity e JOIN document d USING(id)
 WHERE e.parent_id=$1 AND d.role='content' ORDER BY e.id LIMIT 1`, documentBoard).Scan(&first))
	var picked struct{ Post, Node row }
	require.Empty(t, f.call(t, f.admin, `query($id:UUID!){post(id:$id){`+shape+`} node(id:$id){... on Post{`+shape+`}}}`,
		map[string]any{"id": documentBoard}, &picked))
	require.NotNil(t, picked.Post.Content.Framing)
	require.NotNil(t, picked.Node.Content.Framing)
	require.Equal(t, first, picked.Post.Content.Framing.Document.ID)
	require.Equal(t, first, picked.Node.Content.Framing.Document.ID)

	_, err = f.pool.Exec(ctx, `DELETE FROM inheritance WHERE target_type='document'`)
	require.NoError(t, err)
	f.serving.Reset()
	var masked struct{ Post row }
	require.Empty(t, f.call(t, f.admin, `query($id:UUID!){post(id:$id){`+shape+`}}`,
		map[string]any{"id": documentBoard}, &masked))
	require.Equal(t, "document", masked.Post.Content.FramingKind)
	require.Nil(t, masked.Post.Content.Framing)
}
