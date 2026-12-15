package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestCreateSpaceFromTemplateWithBlankDocumentsOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	f := newDocumentFixture(t)
	files.bind(t, f.pool)
	files.outsideTx.Store(f.serving)
	t.Run("the memo dialog reads its share URL", func(t *testing.T) {
		var space, post, memo string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT s.handle,p.handle,d.handle FROM entity d
	JOIN entity p ON p.id=d.parent_id JOIN entity s ON s.id=p.parent_id WHERE d.id=$1`,
			f.memo).Scan(&space, &post, &memo))
		const query = `query($id:UUID!){node(id:$id){id ... on Document{url about {displayName} can{edit rename delete sign}}}}`
		var result struct {
			Node struct {
				ID  uuid.UUID
				URL *string
			}
		}
		require.Empty(t, f.call(t, f.admin, query, map[string]any{"id": f.memo}, &result))
		require.Equal(t, f.memo, result.Node.ID)
		require.NotNil(t, result.Node.URL)
		require.Equal(t, "/"+space+"/collaboration/"+post+"/"+memo, *result.Node.URL)
		var reopened struct {
			Resolve struct{ Node struct{ ID uuid.UUID } }
		}
		require.Empty(t, f.call(t, f.admin, `query($url:String!){resolve(url:$url){node{id}}}`,
			map[string]any{"url": *result.Node.URL}, &reopened))
		require.Equal(t, f.memo, reopened.Resolve.Node.ID)
	})
	var template, body uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO template(id,kind)
 VALUES(create_entity_with_profile('template',$1,NULL,'Empty document template',p_created_by=>$2),'space') RETURNING id`,
		f.space, f.admin).Scan(&template))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,'empty-documents','Empty documents',
 '{"allow_subspaces":true,"allow_callouts":true,"parent_rights_policy":"inherit"}',NULL,$2)`, template, f.admin).Scan(&body))
	stage := postControlsStage(t, &documentFixture{pool: f.pool, space: body, admin: f.admin})
	var memo uuid.UUID
	for _, docType := range []string{"excalidraw", "richtext"} {
		require.NoError(t, f.pool.QueryRow(t.Context(), `WITH made AS (
 INSERT INTO post(id,content_kind,stage_id)
 VALUES(create_entity_with_profile('post',$1,NULL,$3,NULL,NULL,$2),'document',$4) RETURNING id
)
INSERT INTO document(id,doc_type,role)
SELECT create_entity_with_profile('document',id,NULL,$3,NULL,NULL,$2,$3::authz_entity_kind),$3::authz_entity_kind,'content'
FROM made RETURNING id`, body, f.admin, docType, stage).Scan(&memo))
	}
	blueprint := map[string]any{"v": 1, "root": "space", "nodes": []any{map[string]any{
		"key": "space", "parent": nil, "type": "space", "profile": map[string]any{"display_name": "From empty documents"},
	}}}
	var result struct {
		CreateSpace struct{ Node struct{ ID uuid.UUID } }
	}
	require.Empty(t, f.call(t, f.admin, `mutation($input:CreateSpaceInput!){createSpace(input:$input){node{id}}}`,
		map[string]any{"input": map[string]any{"parent": f.space, "template": template, "blueprint": blueprint}}, &result))
	space := result.CreateSpace.Node.ID
	require.NotEqual(t, uuid.Nil, space)
	var kinds []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(d.doc_type::text ORDER BY d.doc_type::text)
FROM entity p JOIN entity e ON e.parent_id=p.id JOIN document d ON d.id=e.id
WHERE p.parent_id=$1 AND d.content_file_id IS NULL`, space).Scan(&kinds))
	require.Equal(t, []string{"excalidraw", "richtext"}, kinds)

	t.Run("append a saved memo and a blank whiteboard", func(t *testing.T) {
		ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
		snapshot := encodePostCopySnapshot(t, true, nil)
		original := storePostCopySnapshot(t, f, ctx, memo, snapshot)
		const apply = `mutation($space:UUID!,$template:UUID!){applyTemplate(target:$space,template:$template,mode:"add"){node{id}}}`
		require.Empty(t, f.call(t, f.admin, apply, map[string]any{"space": space, "template": template}, new(any)))
		var copied uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT d.id FROM entity p JOIN entity e ON e.parent_id=p.id
 JOIN document d ON d.id=e.id WHERE p.parent_id=$1 AND d.doc_type='richtext' AND d.content_file_id IS NOT NULL`, space).Scan(&copied))
		file, content := readPostCopySnapshot(t, f, ctx, copied)
		require.NotEqual(t, original, file)
		require.Equal(t, snapshot, content)
		var blankBoards int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity p JOIN entity e ON e.parent_id=p.id
 JOIN document d ON d.id=e.id WHERE p.parent_id=$1 AND d.doc_type='excalidraw' AND d.content_file_id IS NULL`, space).Scan(&blankBoards))
		require.Equal(t, 2, blankBoards)
	})
}
