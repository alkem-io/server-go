package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"image"
	"image/png"
	"maps"
	"net/http"
	"strings"
	"testing"

	yjs "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func seedDocumentPost(t *testing.T, f *documentFixture, parent uuid.UUID, responsePolicy string) uuid.UUID {
	t.Helper()
	var post uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,allowed_response_types,response_policy)
 SELECT create_entity_with_profile('post',$1,NULL,'Document slot',NULL,NULL,$2),'document',
  ARRAY(SELECT CASE subtype WHEN 'excalidraw' THEN 'whiteboard' WHEN 'richtext' THEN 'memo' ELSE 'collabora_document' END
 FROM jsonb_array_elements_text($3::jsonb->'allowed_document_types') WITH ORDINALITY AS d(subtype,position) ORDER BY position),$3::jsonb
 RETURNING id`, parent, f.admin, responsePolicy).Scan(&post))
	return post
}

func seedAuthoringDocumentPost(t *testing.T, f *documentFixture) uuid.UUID {
	t.Helper()
	var template uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO template(id,kind)
 VALUES(create_entity_with_profile('template',$1,NULL,'Post template',p_created_by=>$2),'post') RETURNING id`, f.space, f.admin).Scan(&template))
	return seedDocumentPost(t, f, template, `{}`)
}

func writePostDocuments(t *testing.T, f *documentFixture, actor uuid.UUID, write func(context.Context, app.Transaction) error) error {
	t.Helper()
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	return f.documents.Tx.WithTx(ctx, write)
}

func TestCorePostCopiesCollaborativeSnapshotsOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	configureCollab(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	f := newDocumentFixture(t, postPageTracer{})
	files.bind(t, f.pool)
	files.outsideTx.Store(f.serving)
	postControlsStage(t, f)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	var template uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('template',$1,'with-snapshots','Snapshot template',
 NULL,NULL,$2,p_detail=>'{"kind":"post","captured_at":"2026-11-01T12:00:00Z"}')`, f.space, f.admin).Scan(&template))
	body := seedDocumentPost(t, f, template, `{"allowed_document_types":["richtext"]}`)
	board, codes := f.createDocument(t, f.admin, map[string]any{"parent": body, "role": "CONTENT", "docType": "EXCALIDRAW", "displayName": "Board"})
	require.Empty(t, codes)
	memo, codes := f.createDocument(t, f.admin, map[string]any{"parent": body, "role": "RESPONSE_DEFAULT", "docType": "RICHTEXT", "displayName": "Memo"})
	require.Empty(t, codes)

	var imageBytes bytes.Buffer
	require.NoError(t, png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	var privateBucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT entity_bucket($1)`, f.outsider).Scan(&privateBucket))
	private, err := f.documents.Files.Ingest(ctx, app.InternalFileCreate{Bucket: privateBucket, Creator: f.outsider,
		Name: "private.png", MIME: "image/png", Temporary: true}, imageBytes.Bytes())
	require.NoError(t, err)
	unknown := uuid.New()
	type snapshotFixture struct {
		role        string
		document    uuid.UUID
		contentFile uuid.UUID
		snapshot    []byte
		images      []uuid.UUID
		values      []string
		memo        bool
	}
	sources := []snapshotFixture{{role: "content", document: board}, {role: "response_default", document: memo, memo: true}}
	for i := range sources {
		source := &sources[i]
		for range 2 {
			id, err := f.documents.Files.Ingest(ctx, app.InternalFileCreate{Bucket: source.document, Creator: f.admin,
				Name: "source.png", MIME: "image/png"}, imageBytes.Bytes())
			require.NoError(t, err)
			_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, source.document, id)
			require.NoError(t, err)
			source.images = append(source.images, id)
		}
		source.values = []string{source.images[0].String(), "/api/files/" + source.images[1].String() + "?old=1", private.String(), unknown.String(), source.images[0].String()}
		source.snapshot = encodePostCopySnapshot(t, source.memo, source.values)
		source.contentFile = storePostCopySnapshot(t, f, ctx, source.document, source.snapshot)
	}

	input := map[string]any{"in": map[string]any{"parent": f.space, "template": template,
		"blueprint": map[string]any{"root": "post", "nodes": []any{map[string]any{"key": "post", "parent": nil,
			"profile": map[string]any{"display_name": "Native copy"}}}},
	}}
	var result map[string]any
	require.NotEmpty(t, f.call(t, f.outsider, postControlsCreateMutation, input, &result))
	require.Zero(t, files.blobReads.Load())
	refused := maps.Clone(input["in"].(map[string]any))
	refused["parent"] = uuid.New()
	require.NotEmpty(t, f.call(t, f.admin, postControlsCreateMutation, map[string]any{"in": refused}, &result))
	require.Zero(t, files.blobReads.Load())
	withoutFiles := f.documents.Files
	f.documents.Files = nil
	require.Contains(t, f.call(t, f.admin, postControlsCreateMutation, input, &result), "UNAVAILABLE")
	f.documents.Files = withoutFiles
	files.refuseBlob.Store(true)
	require.Contains(t, f.call(t, f.admin, postControlsCreateMutation, input, &result), "UNAVAILABLE")
	files.refuseBlob.Store(false)
	files.refuse.Store(http.StatusServiceUnavailable)
	require.Contains(t, f.call(t, f.admin, postControlsCreateMutation, input, &result), "UNAVAILABLE")
	files.refuse.Store(0)
	reads := files.blobReads.Load()
	creates := files.creates.Load()
	require.Empty(t, f.call(t, f.admin, postControlsCreateMutation, input, &result))
	post := createdPostID(t, result)
	require.EqualValues(t, reads+2, files.blobReads.Load())
	require.EqualValues(t, creates+2, files.creates.Load())
	for _, source := range sources {
		var copied uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT d.id FROM document d JOIN entity e USING(id)
 WHERE e.parent_id=$1 AND d.role=$2`, post, source.role).Scan(&copied))
		content, snapshot := readPostCopySnapshot(t, f, ctx, copied)
		require.NotEqual(t, source.contentFile, content)
		doc := yjs.NewDoc("copied assets")
		require.NoError(t, yjs.ApplyUpdateV2(doc, snapshot, nil))
		var values []string
		if source.memo {
			require.Len(t, doc.GetXMLFragment("default").ToArray(), 3)
			values = decodePostCopySnapshot(t, true, snapshot, 3)
		} else {
			files := doc.GetMap("files")
			require.Len(t, files.Entries(), 3)
			require.Nil(t, files.Get("c"))
			require.Nil(t, files.Get("d"))
			values = []string{files.Get("a").(string), files.Get("b").(string), files.Get("e").(string)}
		}
		doc.Destroy()
		require.Equal(t, values[0], values[2], "a repeated source keeps one new asset identity")
		legacy, present := strings.CutPrefix(values[1], "/api/files/")
		require.True(t, present)
		legacy, present = strings.CutSuffix(legacy, "?old=1")
		require.True(t, present)
		for i, id := range []uuid.UUID{uuid.MustParse(values[0]), uuid.MustParse(legacy)} {
			require.NotEqual(t, source.images[i], id)
			require.EqualValues(t, 7, id.Version())
			var sameBlob, newOwner, oldOwner bool
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT new.content_hash=old.content_hash,new.bucket_id=entity_bucket($3)
 AND new.owner_entity_id IS NOT DISTINCT FROM $3,old.owner_entity_id IS NOT DISTINCT FROM $4
 FROM file new,file old WHERE new.id=$1 AND old.id=$2`, id, source.images[i], copied, source.document).Scan(&sameBlob, &newOwner, &oldOwner))
			require.True(t, sameBlob)
			require.True(t, newOwner)
			require.True(t, oldOwner)
		}
		original, bytes := readPostCopySnapshot(t, f, ctx, source.document)
		require.Equal(t, source.contentFile, original)
		require.Equal(t, source.snapshot, bytes)
	}

	changeSource := func() {
		_, err := f.pool.Exec(ctx, `UPDATE document SET content_file_id=NULL WHERE id=$1`, board)
		assert.NoError(t, err)
	}
	files.beforeCreate.Store(&changeSource)
	require.Contains(t, f.call(t, f.admin, postControlsCreateMutation, input, &result), "CONFLICT")
	files.beforeCreate.Store(nil)
	_, err = f.pool.Exec(ctx, `UPDATE document SET content_file_id=$2 WHERE id=$1`, board, sources[0].contentFile)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=NULL WHERE id=$1`, sources[0].contentFile)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE file SET created_by=$2 WHERE id=$1`, sources[0].contentFile, f.outsider)
	require.NoError(t, err)
	reads = files.blobReads.Load()
	require.Contains(t, f.call(t, f.admin, postControlsCreateMutation, input, &result), "NOT_FOUND")
	require.Equal(t, reads, files.blobReads.Load(), "an unreadable snapshot is never fetched")
	_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, board, sources[0].contentFile)
	require.NoError(t, err)

	// Revoke access during staging while retaining the file row. The write must recheck READ.
	before := func() {
		_, err := f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=NULL WHERE id=$1`, sources[0].images[0])
		assert.NoError(t, err)
		_, err = f.pool.Exec(ctx, `UPDATE file SET created_by=$2 WHERE id=$1`, sources[0].images[0], f.outsider)
		assert.NoError(t, err)
	}
	files.beforeCreate.Store(&before)
	require.Contains(t, f.call(t, f.admin, postControlsCreateMutation, input, &result), "NOT_FOUND")
	files.beforeCreate.Store(nil)
	var survives bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM file WHERE id=$1)`, sources[0].images[0]).Scan(&survives))
	require.True(t, survives)
	var postCount int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity e JOIN profile p ON p.entity_id=e.id
 WHERE e.parent_id=$1 AND e.entity_type='post' AND p.display_name='Native copy'`, f.space).Scan(&postCount))
	require.Equal(t, 1, postCount)

	storePostCopySnapshot(t, f, ctx, board, encodePostCopySnapshot(t, false, []string{unknown.String()}))
	emptyFile := storePostCopySnapshot(t, f, ctx, memo, encodePostCopySnapshot(t, true, nil))
	creates = files.creates.Load()
	require.Empty(t, f.call(t, f.admin, postControlsCreateMutation, input, &result))
	require.EqualValues(t, creates+1, files.creates.Load(), "only the board with an unavailable file needs a rewritten snapshot")
	var copiedBoard, copiedMemo uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT
 (SELECT d.id FROM document d JOIN entity e USING(id) WHERE e.parent_id=$1 AND d.role='content'),
 (SELECT d.id FROM document d JOIN entity e USING(id) WHERE e.parent_id=$1 AND d.role='response_default')`,
		createdPostID(t, result)).Scan(&copiedBoard, &copiedMemo))
	_, copiedBytes := readPostCopySnapshot(t, f, ctx, copiedBoard)
	decoded := yjs.NewDoc("board without missing assets")
	t.Cleanup(decoded.Destroy)
	require.NoError(t, yjs.ApplyUpdateV2(decoded, copiedBytes, nil))
	require.Empty(t, decoded.GetMap("files").Entries())
	require.Empty(t, decoded.GetMap("elements").Entries())
	require.True(t, f.sameBytes(t, copiedMemo, emptyFile))
}

func TestCoreSubspaceTemplateCopiesWhiteboardImages(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	f := newDocumentFixture(t)
	files.bind(t, f.pool)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('boolean',true,NULL,NULL)::authz_scalar
WHERE entity_id=$1 AND fact_id='allow_subspaces'`, f.space)
	require.NoError(t, err)
	var template, body uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('template',$1,'board-template','Board Template',
NULL,NULL,$2,p_detail=>'{"kind":"space","captured_at":"2026-11-01T12:00:00Z","settings":{"level":1}}')`, f.space, f.admin).Scan(&template))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,'board-template-body','Template Body',
'{"allow_callouts":true,"parent_rights_policy":"inherit"}',NULL,$2)`, template, f.admin).Scan(&body))
	stage := postControlsStage(t, &documentFixture{pool: f.pool, space: body, admin: f.admin})
	post := seedDocumentPost(t, f, body, `{}`)
	_, err = f.pool.Exec(ctx, `UPDATE post SET stage_id=$2 WHERE id=$1`, post, stage)
	require.NoError(t, err)
	board, codes := f.createDocument(t, f.admin, map[string]any{"parent": post, "role": "CONTENT", "docType": "EXCALIDRAW", "displayName": "Board"})
	require.Empty(t, codes)
	var imageBytes bytes.Buffer
	require.NoError(t, png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	imageID, err := f.documents.Files.Ingest(ctx, app.InternalFileCreate{Bucket: board, Creator: f.admin,
		Name: "source.png", MIME: "image/png"}, imageBytes.Bytes())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, board, imageID)
	require.NoError(t, err)
	external := "https://example.test/api/files/" + imageID.String()
	snapshot := encodePostCopySnapshot(t, false, []string{strings.ToUpper(imageID.String()), imageID.String(), external})
	storePostCopySnapshot(t, f, ctx, board, snapshot)
	const create = `mutation($input:CreateSpaceInput!){createSpace(input:$input){node{id}}}`
	var result struct {
		CreateSpace struct{ Node struct{ ID uuid.UUID } }
	}
	blueprint := map[string]any{"v": 1, "root": "space", "nodes": []any{map[string]any{
		"key": "space", "parent": nil, "type": "space", "profile": map[string]any{"display_name": "Copied board subspace"},
	}}}
	require.Empty(t, f.call(t, f.admin, create, map[string]any{"input": map[string]any{
		"parent": f.space, "template": template, "blueprint": blueprint,
	}}, &result))
	var copied uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT d.id FROM document d JOIN entity child ON child.id=d.id
JOIN entity p ON p.id=child.parent_id WHERE p.parent_id=$1 AND d.role='content'`, result.CreateSpace.Node.ID).Scan(&copied))
	_, content := readPostCopySnapshot(t, f, ctx, copied)
	locators := decodePostCopySnapshot(t, false, content, 3)
	newImage, err := uuid.Parse(locators[0])
	require.NoError(t, err)
	require.NotEqual(t, imageID, newImage)
	require.Equal(t, []string{newImage.String(), newImage.String(), external}, locators)
	var owner uuid.UUID
	var sameBlob bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT n.owner_entity_id,n.content_hash=s.content_hash
FROM file n CROSS JOIN file s WHERE n.id=$1 AND s.id=$2`, newImage, imageID).Scan(&owner, &sameBlob))
	require.Equal(t, copied, owner)
	require.True(t, sameBlob)
	_, unchanged := readPostCopySnapshot(t, f, ctx, board)
	require.Equal(t, snapshot, unchanged)
}

func TestCoreCreateDocumentCopiesSavedWhiteboardOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	f := newDocumentFixture(t)
	files.bind(t, f.pool)
	files.outsideTx.Store(f.serving)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	var imageBytes bytes.Buffer
	require.NoError(t, png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	imageID, err := f.documents.Files.Ingest(ctx, app.InternalFileCreate{Bucket: f.whiteboard, Creator: f.admin,
		Name: "source.png", MIME: "image/png"}, imageBytes.Bytes())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.whiteboard, imageID)
	require.NoError(t, err)
	snapshot := encodePostCopySnapshot(t, false, []string{imageID.String()})
	sourceFile := storePostCopySnapshot(t, f, ctx, f.whiteboard, snapshot)
	input := map[string]any{"parent": f.space, "sourceDocument": f.whiteboard, "docType": "EXCALIDRAW", "draft": true, "draftPurpose": "CALLOUT_DRAFT", "displayName": "Copied board"}
	_, codes := f.createDocument(t, f.outsider, input)
	require.Equal(t, []string{"NOT_FOUND"}, codes)
	require.Zero(t, files.blobReads.Load(), "a denied source is never fetched")
	files.refuseBlob.Store(true)
	_, codes = f.createDocument(t, f.admin, input)
	require.Equal(t, []string{"UNAVAILABLE"}, codes)
	files.refuseBlob.Store(false)
	copyID, codes := f.createDocument(t, f.admin, input)
	require.Empty(t, codes)
	copiedFile, copiedBytes := readPostCopySnapshot(t, f, ctx, copyID)
	require.NotEqual(t, sourceFile, copiedFile)
	copiedImage := uuid.MustParse(decodePostCopySnapshot(t, false, copiedBytes, 1)[0])
	require.NotEqual(t, imageID, copiedImage)
	var owned, sameBlob, draft bool
	var title string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.owner_entity_id=$1,a.content_hash=b.content_hash,d.draft_expires_at IS NOT NULL,p.display_name
	 FROM document d JOIN profile p ON p.entity_id=d.id, file a, file b WHERE d.id=$1 AND a.id=$2 AND b.id=$3`,
		copyID, copiedImage, imageID).Scan(&owned, &sameBlob, &draft, &title))
	require.True(t, owned)
	require.True(t, sameBlob)
	require.True(t, draft)
	require.Equal(t, "Copied board", title)
	originalFile, originalBytes := readPostCopySnapshot(t, f, ctx, f.whiteboard)
	require.Equal(t, sourceFile, originalFile)
	require.Equal(t, snapshot, originalBytes)

	change := func() {
		_, err := f.pool.Exec(ctx, `UPDATE document SET content_file_id=NULL WHERE id=$1`, f.whiteboard)
		assert.NoError(t, err)
	}
	files.beforeCreate.Store(&change)
	_, codes = f.createDocument(t, f.admin, input)
	require.Equal(t, []string{"CONFLICT"}, codes)
}

func TestCoreUpdatePostCopiesSavedWhiteboardSlotsOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	f := newDocumentFixture(t)
	files.bind(t, f.pool)
	files.outsideTx.Store(f.serving)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	var pngData bytes.Buffer
	require.NoError(t, png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	imageID, err := f.documents.Files.Ingest(ctx, app.InternalFileCreate{Bucket: f.whiteboard, Creator: f.admin,
		Name: "board.png", MIME: "image/png"}, pngData.Bytes())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.whiteboard, imageID)
	require.NoError(t, err)
	snapshot := encodePostCopySnapshot(t, false, []string{imageID.String()})
	originalFile := storePostCopySnapshot(t, f, ctx, f.whiteboard, snapshot)
	post := seedDocumentPost(t, f, f.space, `{"allowed_document_types":["excalidraw"]}`)
	previous, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": post, "displayName": "Previous", "docType": "EXCALIDRAW", "role": "CONTENT",
	})
	require.Empty(t, codes)

	const update = `mutation($post:UUID!,$slot:JSON!) {
		updatePost(id:$post,content:$slot,responseDefaults:$slot){node{id}}
	}`
	vars := map[string]any{"post": post, "slot": map[string]any{
		"document": map[string]any{"sourceDocument": f.whiteboard},
	}}
	require.NotEmpty(t, f.call(t, f.outsider, update, vars, new(any)))
	require.Zero(t, files.blobReads.Load())
	files.refuseBlob.Store(true)
	require.Equal(t, []string{"UNAVAILABLE"}, f.call(t, f.admin, update, vars, new(any)))
	files.refuseBlob.Store(false)
	var existing uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT d.id FROM document d JOIN entity e USING(id)
		WHERE e.parent_id=$1 AND d.role='content'`, post).Scan(&existing))
	require.Equal(t, previous, existing)

	require.Empty(t, f.call(t, f.admin, update, vars, new(any)))
	copiedImages := make([]uuid.UUID, 1, 3)
	copiedImages[0] = imageID
	for _, role := range []string{"content", "response_default"} {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT d.id FROM document d JOIN entity e USING(id)
			WHERE e.parent_id=$1 AND d.role=$2`, post, role).Scan(&id))
		require.NotEqual(t, previous, id)
		copiedFile, copiedBytes := readPostCopySnapshot(t, f, ctx, id)
		require.NotEqual(t, originalFile, copiedFile)
		copiedImage := uuid.MustParse(decodePostCopySnapshot(t, false, copiedBytes, 1)[0])
		require.NotContains(t, copiedImages, copiedImage)
		copiedImages = append(copiedImages, copiedImage)
		var owner uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT owner_entity_id FROM file WHERE id=$1`, copiedImage).Scan(&owner))
		require.Equal(t, id, owner)
	}
	stillOwned, stillSaved := readPostCopySnapshot(t, f, ctx, f.whiteboard)
	require.Equal(t, originalFile, stillOwned)
	require.Equal(t, snapshot, stillSaved)
}

func TestCoreCreatePostAdoptsCopiedDocumentDraftsOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	f := newDocumentFixture(t)
	files.bind(t, f.pool)
	officeFlag(t, f)
	postControlsStage(t, f)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	_, err := f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.office, f.content)
	require.NoError(t, err)
	boardFile := storePostCopySnapshot(t, f, ctx, f.whiteboard, encodePostCopySnapshot(t, false, nil))
	boardDraft, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": f.space, "sourceDocument": f.whiteboard, "docType": "EXCALIDRAW", "draft": true, "draftPurpose": "CALLOUT_DRAFT",
	})
	require.Empty(t, codes)
	officeDraft, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": f.space, "sourceDocument": f.office, "docType": "OFFICE_TEXT", "draft": true, "draftPurpose": "CALLOUT_DRAFT",
	})
	require.Empty(t, codes)
	blueprint := postControlsBlueprint("document", "Copied framing and default", map[string]any{
		"response_kind": "document", "response_policy": map[string]any{"allowed_document_types": []string{"excalidraw"}},
	}, nil)
	blueprint["nodes"] = append(blueprint["nodes"].([]any),
		map[string]any{"key": "body", "parent": "post", "type": "document", "role": "CONTENT", "adopt": officeDraft},
		map[string]any{"key": "response", "parent": "post", "type": "document", "role": "RESPONSE_DEFAULT", "adopt": boardDraft})
	post, codes := postControlsCreate(t, f, f.admin, f.space, blueprint)
	require.Empty(t, codes)
	for id, role := range map[uuid.UUID]string{officeDraft: "content", boardDraft: "response_default"} {
		var parent uuid.UUID
		var slot string
		var permanent bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.parent_id,d.role,d.draft_expires_at IS NULL
			FROM document d JOIN entity e USING(id) WHERE d.id=$1`, id).Scan(&parent, &slot, &permanent))
		require.Equal(t, post, parent)
		require.Equal(t, role, slot)
		require.True(t, permanent)
	}
	require.True(t, f.sameBytes(t, boardDraft, boardFile))
	require.True(t, f.sameBytes(t, officeDraft, f.content))
}

func encodePostCopySnapshot(t *testing.T, memo bool, values []string) []byte {
	t.Helper()
	doc := yjs.NewDoc("source")
	for i, value := range values {
		if memo {
			image := yjs.NewYXmlElement("image")
			image.SetAttribute("src", value)
			doc.GetXMLFragment("default").Push(yjs.ArrayAny{image})
		} else {
			key := string(rune('a' + i))
			doc.GetMap("files").Set(key, value)
			doc.GetMap("elements").Set(key, yjs.NewYMap(map[string]any{"type": "image", "fileId": key}))
		}
	}
	snapshot, err := yjs.EncodeStateAsUpdateV2(doc, nil)
	require.NoError(t, err)
	return snapshot
}

func decodePostCopySnapshot(t *testing.T, memo bool, snapshot []byte, count int) []string {
	t.Helper()
	doc := yjs.NewDoc("copy")
	require.NoError(t, yjs.ApplyUpdateV2(doc, snapshot, nil))
	values := make([]string, count)
	for i := range values {
		if memo {
			values[i] = doc.GetXMLFragment("default").Get(i).(*yjs.YXmlElement).GetAttribute("src").(string)
		} else {
			values[i] = doc.GetMap("files").Get(string(rune('a' + i))).(string)
		}
	}
	return values
}

func storePostCopySnapshot(t *testing.T, f *documentFixture, ctx context.Context, document uuid.UUID, snapshot []byte) uuid.UUID {
	t.Helper()
	file, err := f.documents.Files.Ingest(ctx, app.InternalFileCreate{Bucket: document, Creator: f.admin,
		Name: "collaboration-snapshot", MIME: "application/octet-stream"}, snapshot)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, document, file)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE document SET content_file_id=$2,content_version=content_version+1 WHERE id=$1`, document, file)
	require.NoError(t, err)
	return file
}

func readPostCopySnapshot(t *testing.T, f *documentFixture, ctx context.Context, document uuid.UUID) (uuid.UUID, []byte) {
	t.Helper()
	var id uuid.UUID
	var digest []byte
	var size int64
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT f.id,f.content_hash,f.size
 FROM document d JOIN file f ON f.id=d.content_file_id WHERE d.id=$1`, document).Scan(&id, &digest, &size))
	var hash [sha256.Size]byte
	copy(hash[:], digest)
	data, err := f.documents.Files.ReadBlob(ctx, hash, size)
	require.NoError(t, err)
	return id, data
}

func TestPostDocumentsAdoptAnUnexpiredSameSpaceDraft(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	configureCollab(t)
	f := newDocumentFixture(t)
	draft, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": f.space, "displayName": "Draft to adopt", "docType": "EXCALIDRAW", "draft": true, "draftPurpose": "CALLOUT_DRAFT",
	})
	require.Empty(t, codes)
	file := f.uploaded(t, draft, f.admin, "application/octet-stream", "snapshot")
	_, err := f.pool.Exec(t.Context(), `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, draft, file)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET content_file_id=$2,content_version=3 WHERE id=$1`, draft, file)
	require.NoError(t, err)

	post := seedDocumentPost(t, f, f.space, `{"allowed_document_types":["excalidraw"]}`)
	var foreignSpace uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT parent_id FROM entity WHERE id=$1`, f.publicBoard).Scan(&foreignSpace))
	foreignPost := seedDocumentPost(t, f, foreignSpace, `{}`)
	textPost := seedDocumentPost(t, f, f.space, `{}`)
	_, err = f.pool.Exec(t.Context(), `UPDATE post SET content_kind='text' WHERE id=$1`, textPost)
	require.NoError(t, err)
	adopt := func(actor, destination uuid.UUID, role app.PostDocumentRole) error {
		return writePostDocuments(t, f, actor, func(ctx context.Context, tx app.Transaction) error {
			return app.AdoptDraft(ctx, tx, draft, destination, role)
		})
	}
	require.ErrorIs(t, adopt(f.member, post, app.PostDocumentContent), app.ErrInvalidDraftAdoption)
	require.ErrorIs(t, adopt(f.admin, foreignPost, app.PostDocumentContent), app.ErrCrossSpaceDraftAdoption)
	require.ErrorIs(t, adopt(f.admin, uuid.New(), app.PostDocumentContent), app.ErrInvalidDraftAdoption)
	require.ErrorIs(t, adopt(f.admin, f.space, app.PostDocumentContent), app.ErrInvalidDraftAdoption)
	require.ErrorIs(t, adopt(f.admin, textPost, app.PostDocumentContent), app.ErrInvalidDraftAdoption)
	require.ErrorIs(t, adopt(f.admin, f.officePost, app.PostDocumentResponseDefault), app.ErrInvalidDraftAdoption)
	require.ErrorIs(t, adopt(f.admin, seedAuthoringDocumentPost(t, f), app.PostDocumentContent), app.ErrInvalidDraftAdoption)
	require.ErrorIs(t, adopt(f.admin, post, app.PostDocumentRole("standalone")), app.ErrInvalidDraftAdoption)
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET draft_expires_at=now()-interval '1 hour' WHERE id=$1`, draft)
	require.NoError(t, err)
	require.ErrorIs(t, adopt(f.admin, post, app.PostDocumentContent), app.ErrInvalidDraftAdoption)
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET draft_expires_at=now()+interval '1 hour' WHERE id=$1`, draft)
	require.NoError(t, err)
	require.NoError(t, adopt(f.admin, post, app.PostDocumentContent))
	require.ErrorIs(t, adopt(f.admin, post, app.PostDocumentResponseDefault), app.ErrInvalidDraftAdoption)

	var parent, sameFile uuid.UUID
	var role string
	var permanent, ownsFile bool
	var version int64
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT e.parent_id,d.role,d.content_file_id,d.content_version,
 d.draft_expires_at IS NULL,EXISTS(SELECT FROM file WHERE id=d.content_file_id AND owner_entity_id=d.id)
 FROM document d JOIN entity e USING(id) WHERE d.id=$1`, draft).
		Scan(&parent, &role, &sameFile, &version, &permanent, &ownsFile))
	require.Equal(t, post, parent)
	require.Equal(t, string(app.PostDocumentContent), role)
	require.Equal(t, file, sameFile)
	require.EqualValues(t, 3, version)
	require.True(t, permanent)
	require.True(t, ownsFile)
	opened, codes := f.open(t, f.admin, draft)
	require.Empty(t, codes)
	require.Equal(t, "COLLAB", opened.Kind)

	responseDraft, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": f.space, "displayName": "Response default", "docType": "EXCALIDRAW", "draft": true, "draftPurpose": "CALLOUT_DRAFT",
	})
	require.Empty(t, codes)
	require.ErrorIs(t, writePostDocuments(t, f, f.admin, func(ctx context.Context, tx app.Transaction) error {
		return app.AdoptDraft(ctx, tx, responseDraft, post, app.PostDocumentContent)
	}), app.ErrInvalidDraftAdoption)
	require.NoError(t, writePostDocuments(t, f, f.admin, func(ctx context.Context, tx app.Transaction) error {
		return app.AdoptDraft(ctx, tx, responseDraft, post, app.PostDocumentResponseDefault)
	}))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT role FROM document WHERE id=$1`, responseDraft).Scan(&role))
	require.Equal(t, string(app.PostDocumentResponseDefault), role)
}

func TestPostDocumentsCopyAndRetireOfficeFiles(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	container := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", container.serve(t))
	f := newDocumentFixture(t)
	container.bind(t, f.pool)
	officeFlag(t, f)
	_, err := f.pool.Exec(t.Context(), `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.office, f.content)
	require.NoError(t, err)
	post := seedDocumentPost(t, f, f.space, `{"allowed_document_types":["office_text"]}`)
	authoring := seedAuthoringDocumentPost(t, f)
	copyDocument := func(actor, source, destination uuid.UUID, role app.PostDocumentRole) (uuid.UUID, error) {
		var id uuid.UUID
		err := writePostDocuments(t, f, actor, func(ctx context.Context, tx app.Transaction) error {
			var err error
			id, err = f.documents.CopyPostDocument(ctx, tx, source, destination, role)
			return err
		})
		return id, err
	}
	_, err = copyDocument(f.outsider, f.office, post, app.PostDocumentContent)
	require.ErrorIs(t, err, domain.ErrNotFound)
	blank, err := copyDocument(f.admin, f.whiteboard, post, app.PostDocumentContent)
	require.NoError(t, err)
	var blankFile *uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT content_file_id FROM document WHERE id=$1`, blank).Scan(&blankFile))
	require.Nil(t, blankFile)
	_, err = copyDocument(f.admin, f.office, post, app.PostDocumentRole("standalone"))
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = copyDocument(f.admin, f.office, f.space, app.PostDocumentContent)
	require.ErrorIs(t, err, domain.ErrInvalid)
	textPost := seedDocumentPost(t, f, f.space, `{}`)
	_, err = f.pool.Exec(t.Context(), `UPDATE post SET content_kind='text' WHERE id=$1`, textPost)
	require.NoError(t, err)
	_, err = copyDocument(f.admin, f.office, textPost, app.PostDocumentContent)
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = copyDocument(f.admin, f.office, authoring, app.PostDocumentResponseDefault)
	require.ErrorIs(t, err, domain.ErrInvalid)
	abort := errors.New("roll back the Office copy")
	require.ErrorIs(t, writePostDocuments(t, f, f.admin, func(ctx context.Context, tx app.Transaction) error {
		_, err := f.documents.CopyPostDocument(ctx, tx, f.office, post, app.PostDocumentResponseDefault)
		require.NoError(t, err)
		require.Zero(t, container.previews.Load(), "the copy is still uncommitted")
		return abort
	}), abort)
	require.Zero(t, container.previews.Load(), "a rolled-back copy should never render")
	live, err := copyDocument(f.admin, f.office, post, app.PostDocumentResponseDefault)
	require.NoError(t, err)
	_, err = copyDocument(f.admin, f.office, post, app.PostDocumentResponseDefault)
	require.ErrorIs(t, err, domain.ErrConflict)
	draft, err := copyDocument(f.admin, f.office, authoring, app.PostDocumentContent)
	require.NoError(t, err)
	liveFile, authoringFile := f.officeContent(t, live).File, f.officeContent(t, draft).File
	require.True(t, f.sameBytes(t, live, f.content))
	require.True(t, f.sameBytes(t, draft, f.content))
	require.NotEqual(t, liveFile, authoringFile)
	require.EqualValues(t, 2, container.previews.Load(), "both committed post copies schedule their previews")
	require.ErrorIs(t, writePostDocuments(t, f, f.admin, func(ctx context.Context, tx app.Transaction) error {
		_, err := f.documents.ReplacePostDocument(ctx, tx, post, "standalone", nil, nil)
		return err
	}), domain.ErrInvalid)
	require.ErrorIs(t, writePostDocuments(t, f, f.admin, func(ctx context.Context, tx app.Transaction) error {
		_, err := f.documents.ReplacePostDocument(ctx, tx, f.space, app.PostDocumentContent, nil, nil)
		return err
	}), domain.ErrNotFound)

	replace := func(input *app.CreateDocumentInput) (uuid.UUID, error) {
		var id uuid.UUID
		err := writePostDocuments(t, f, f.admin, func(ctx context.Context, tx app.Transaction) error {
			var err error
			id, err = f.documents.ReplacePostDocument(ctx, tx, post, app.PostDocumentResponseDefault, input, nil)
			return err
		})
		return id, err
	}
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET wopi_lock='live editor',wopi_lock_expires_at=now()+interval '1 hour' WHERE id=$1`, live)
	require.NoError(t, err)
	for _, input := range []*app.CreateDocumentInput{nil, {Source: &live}} {
		id, err := replace(input)
		require.ErrorIs(t, err, app.ErrDocumentLocked)
		require.ErrorIs(t, err, domain.ErrConflict)
		require.Equal(t, uuid.Nil, id)
	}
	requireDocumentDeletionFacts(t, f, live, 0)
	require.Equal(t, liveFile, f.officeContent(t, live).File)
	var sameSlot bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*)=1 AND bool_and(d.id=$2 AND d.content_file_id=$3)
 FROM document d JOIN entity e USING(id) WHERE e.parent_id=$1 AND d.role='response_default'`, post, live, liveFile).Scan(&sameSlot))
	require.True(t, sameSlot)
	_, err = f.pool.Exec(t.Context(), `UPDATE document SET wopi_lock_expires_at=now()-interval '1 hour' WHERE id=$1`, live)
	require.NoError(t, err)
	_, err = replace(&app.CreateDocumentInput{Source: &f.whiteboard})
	require.ErrorIs(t, err, domain.ErrInvalid)
	requireDocumentDeletionFacts(t, f, live, 0)
	holdContent := func(file *uuid.UUID) {
		t.Helper()
		_, err := f.pool.Exec(t.Context(), `UPDATE document SET content_file_id=$2 WHERE id=$1`, f.empty, file)
		require.NoError(t, err)
	}
	holdContent(&liveFile)
	_, err = replace(&app.CreateDocumentInput{Source: &live})
	require.Error(t, err, "replacement cannot retire a file still carried by another document")
	requireDocumentDeletionFacts(t, f, live, 0)
	require.Equal(t, liveFile, f.officeContent(t, live).File)
	holdContent(nil)
	replacement, err := replace(&app.CreateDocumentInput{Source: &live})
	require.NoError(t, err)
	require.EqualValues(t, 3, container.previews.Load(), "only the committed slot replacement schedules a preview")
	require.True(t, f.sameBytes(t, replacement, f.content))
	requireDocumentDeletionFacts(t, f, live, 1)
	id, err := replace(nil)
	require.NoError(t, err)
	require.Equal(t, uuid.Nil, id)
	requireDocumentDeletionFacts(t, f, replacement, 1)
	id, err = replace(nil)
	require.NoError(t, err)
	require.Equal(t, uuid.Nil, id)

	const retire = `mutation($id:UUID!){deletePost(id:$id){deletedId}}`
	input := map[string]any{"id": authoring}
	var deleted struct{ DeletePost struct{ DeletedID uuid.UUID } }
	holdContent(&authoringFile)
	require.NotEmpty(t, f.call(t, f.admin, retire, input, &deleted))
	requireDocumentDeletionFacts(t, f, draft, 0)
	holdContent(nil)
	require.Empty(t, f.call(t, f.admin, retire, input, &deleted))
	require.Equal(t, authoring, deleted.DeletePost.DeletedID)
	for _, id := range []uuid.UUID{draft, live, replacement} {
		var kind string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT entity_type FROM entity WHERE id=$1`, id).Scan(&kind))
		require.Equal(t, "tombstone", kind)
	}
	var copies int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE id IN ($1,$2)`, liveFile, authoringFile).Scan(&copies))
	require.Zero(t, copies)
	var retained bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM file f JOIN blob b ON b.content_hash=f.content_hash WHERE f.id=$1 AND b.committed)`, f.content).Scan(&retained))
	require.True(t, retained)
}

func TestPostDocumentsMoveInheritedBucketUsesAndTransferQuota(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	post := seedDocumentPost(t, f, f.space, `{}`)
	doc, codes := f.createDocument(t, f.admin, map[string]any{"parent": post, "displayName": "Body", "docType": "EXCALIDRAW", "role": "CONTENT"})
	require.Empty(t, codes)
	_, err := f.pool.Exec(t.Context(), `DELETE FROM storage_bucket WHERE entity_id=ANY($1::uuid[])`, []uuid.UUID{post, doc})
	require.NoError(t, err)
	file := f.uploaded(t, f.space, f.admin, "application/octet-stream", "inherited")
	_, err = f.pool.Exec(t.Context(), `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, doc, file)
	require.NoError(t, err)
	var destination uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT parent_id FROM entity WHERE id=$1`, f.publicBoard).Scan(&destination))
	move := func() ([]uuid.UUID, error) {
		var ids []uuid.UUID
		err := writePostDocuments(t, f, f.admin, func(ctx context.Context, tx app.Transaction) error {
			if err := tx.Posts().Move(ctx, post, destination, nil, nil, true); err != nil {
				return err
			}
			var err error
			ids, err = app.MovePostDocumentFiles(ctx, tx, post)
			return err
		})
		return ids, err
	}
	_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=$1`, destination)
	require.NoError(t, err)
	moved, err := move()
	require.ErrorIs(t, err, app.ErrFileQuota)
	require.Empty(t, moved)
	var parent, bucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT e.parent_id,f.bucket_id FROM entity e CROSS JOIN file f WHERE e.id=$1 AND f.id=$2`, post, file).Scan(&parent, &bucket))
	require.Equal(t, f.space, parent)
	require.Equal(t, f.space, bucket)
	_, err = f.pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=3 WHERE entity_id=$1`, destination)
	require.NoError(t, err)
	moved, err = move()
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{file}, moved)
	var oldUsage, newUsage int64
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT f.bucket_id,
 (SELECT COALESCE(sum(size),0) FROM file WHERE bucket_id=$2),
 (SELECT COALESCE(sum(size),0) FROM file WHERE bucket_id=$3)
 FROM file f WHERE f.id=$1`, file, f.space, destination).Scan(&bucket, &oldUsage, &newUsage))
	require.Equal(t, destination, bucket)
	require.Zero(t, oldUsage)
	require.EqualValues(t, 3, newUsage)
	moved, err = move()
	require.NoError(t, err)
	require.Empty(t, moved)
}
