package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPost034OfficeResponseReparentOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	f := newDocumentFixture(t)
	files.bind(t, f.pool)
	officeFlag(t, f)
	postControlsStage(t, f)
	ctx := t.Context()

	collection := func(title, allowed string) uuid.UUID {
		t.Helper()
		id, codes := postControlsCreate(t, f, f.admin, f.space,
			postControlsBlueprint("text", title, map[string]any{"allowed_response_types": []string{allowed}}, nil))
		require.Empty(t, codes)
		return id
	}
	source := collection("Source office collection", "collabora_document")
	destination := collection("Destination office collection", "collabora_document")
	memoOnly := collection("Memo-only collection", "memo")

	_, err := f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.office, f.content)
	require.NoError(t, err)
	document, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": f.space, "sourceDocument": f.office, "docType": "OFFICE_TEXT", "draft": true, "draftPurpose": "CALLOUT_DRAFT",
	})
	require.Empty(t, codes)
	blueprint := postControlsBlueprint("document", "Office reply in transit", map[string]any{}, nil)
	blueprint["nodes"] = append(blueprint["nodes"].([]any),
		map[string]any{"key": "body", "parent": "post", "type": "document", "role": "CONTENT", "adopt": document})
	post, codes := postControlsCreate(t, f, f.admin, source, blueprint)
	require.Empty(t, codes)
	var content uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT content_file_id FROM document WHERE id=$1`, document).Scan(&content))

	const move = `mutation($id:UUID!,$parent:UUID!){movePost(id:$id,parent:$parent){post{id}}}`
	var result struct {
		MovePost struct{ Post struct{ ID uuid.UUID } }
	}
	require.Empty(t, f.call(t, f.admin, move, map[string]any{"id": post, "parent": destination}, &result))
	require.Equal(t, post, result.MovePost.Post.ID)
	verify := func() {
		t.Helper()
		var intact bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS (
 SELECT FROM entity p JOIN entity e ON e.parent_id=p.id JOIN document d ON d.id=e.id
 WHERE p.id=$1 AND p.parent_id=$2 AND d.id=$3 AND d.role='content'
   AND d.doc_type='office_text' AND d.content_file_id=$4
 )`, post, destination, document, content).Scan(&intact))
		require.True(t, intact)
	}
	verify()
	reply := f.graphql(t, ctx, f.admin, move, map[string]any{"id": post, "parent": memoOnly})
	require.Contains(t, reply.Body.String(), "AKP03")
	verify()
}
