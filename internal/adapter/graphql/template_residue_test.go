package graphql_test

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	yjs "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

const residueCreate = `mutation($scope:UUID!,$kind:TemplateKind!,$source:UUID,$blueprint:JSON,$settings:JSON,$init:TemplateInitInput){
 result:createTemplate(scope:$scope,kind:$kind,source:$source,blueprint:$blueprint,settings:$settings,init:$init,about:{displayName:"Template residue"}){
 node{id} omissions{path code}
 }}`

func TestTemplateResidueDuplicateAndWhiteboard(t *testing.T) {
	t.Parallel()
	f := newCaptureFixture(t)
	board, originalImage := f.contentfulStandaloneBoard(t)
	officePost := f.documentPost(t, f.space)
	officeDoc := f.document(t, officePost, "Office framing", "office_text", "content")
	officeBytes := []byte("Office source bytes")
	f.content(t, officeDoc, "framing.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", officeBytes)
	for _, original := range []struct {
		kind, body string
		source     uuid.UUID
	}{
		{"SPACE", "space", f.space}, {"POST", "post", officePost},
		{"DOCUMENT", "document", board},
	} {
		captured := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": original.kind, "source": original.source})
		require.Empty(t, captured.Codes, captured.Messages)
		args := map[string]any{"scope": f.space, "kind": original.kind, "source": captured.ID}
		duplicate := f.writeTemplate(t, f.admin, residueCreate, args)
		require.Empty(t, duplicate.Codes, duplicate.Messages)
		require.NotEqual(t, captured.ID, duplicate.ID)
		require.Equal(t, captured.ID.String(), f.text(t, `SELECT source_entity_id::text FROM template WHERE id=$1`, duplicate.ID))
		require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity WHERE parent_id=$1 AND entity_type=$2`, duplicate.ID, original.body))
		if original.kind == "SPACE" || original.kind == "POST" {
			_, _, digest := f.bodyDocument(t, duplicate.ID, "Office framing")
			if original.kind == "POST" {
				require.Equal(t, sha256.Sum256(nil), [sha256.Size]byte(digest), "TFC3: standalone Callout duplication keeps a blank Office framing")
			} else {
				require.Equal(t, sha256.Sum256(officeBytes), [sha256.Size]byte(digest), "TFC4: Office content copies inside the Space body")
			}
		}
		if original.kind == "DOCUMENT" {
			saved, file, digest := f.bodyDocument(t, duplicate.ID, "Standalone source")
			require.NotEqual(t, original.source, saved)
			require.NotEqual(t, uuid.Nil, file)
			data, err := f.files.ReadBlob(t.Context(), [sha256.Size]byte(digest), 0)
			require.NoError(t, err)
			snapshot := yjs.NewDoc("copied template")
			require.NoError(t, yjs.ApplyUpdateV2(snapshot, data, nil))
			copiedImage := uuid.MustParse(snapshot.GetMap("files").Get("image").(string))
			require.NotEqual(t, originalImage, copiedImage)
			require.Equal(t, saved.String(), f.text(t, `SELECT owner_entity_id::text FROM file WHERE id=$1`, copiedImage))
			require.Equal(t, 1, f.count(t, `SELECT count(*) FROM file f JOIN file src ON src.id=$1 AND f.content_hash=src.content_hash WHERE f.id=$2`, originalImage, copiedImage))
			require.Equal(t, board.String(), f.text(t, `SELECT owner_entity_id::text FROM file WHERE id=$1`, originalImage))
		}
		require.NotEmpty(t, f.writeTemplate(t, f.outsider, residueCreate, args).Codes)
	}
	blank := f.writeTemplate(t, f.admin, residueCreate, map[string]any{"scope": f.space, "kind": "DOCUMENT",
		"init": map[string]any{"document": map[string]any{"docType": "EXCALIDRAW"}}})
	require.Empty(t, blank.Codes, blank.Messages)
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity e JOIN document d USING(id)
WHERE e.parent_id=$1 AND d.content_version=0 AND d.draft_expires_at IS NULL`, blank.ID))
	require.Equal(t, "false", f.text(t, `SELECT template_ready($1)::text`, blank.ID))
}

func TestCreateTemplateFromMemoOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCaptureFixture(t)
	ctx := t.Context()
	memo := f.document(t, f.space, "Source memo", "richtext", "standalone")
	var bucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT entity_bucket($1)`, memo).Scan(&bucket))
	image, err := f.files.store(ctx, bucket, f.admin, &memo, "memo-image.png", "image/png", []byte("memo image"))
	require.NoError(t, err)

	source := yjs.NewDoc("source memo")
	defer source.Destroy()
	text := yjs.NewYXmlText()
	text.Insert(0, "Original memo text", yjs.Object{})
	picture := yjs.NewYXmlElement("image")
	picture.SetAttribute("src", "/api/files/"+image.String())
	source.GetXMLFragment("default").Push(yjs.ArrayAny{text, picture})
	data, err := yjs.EncodeStateAsUpdateV2(source, nil)
	require.NoError(t, err)
	checkpoint := f.content(t, memo, "memo.yjs", "application/octet-stream", data)

	result := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": "DOCUMENT",
		"init": map[string]any{"document": map[string]any{"docType": "RICHTEXT", "sourceDocument": memo}}})
	require.Empty(t, result.Codes, result.Messages)
	require.Empty(t, result.Omissions)

	document, copiedCheckpoint, hash := f.bodyDocument(t, result.ID, "Captured template")
	require.NotEqual(t, checkpoint, copiedCheckpoint)
	body := f.boardSnapshot(t, hash).GetXMLFragment("default")
	require.Equal(t, "Original memo text", body.Get(0).(*yjs.YXmlText).ToDelta(nil, nil, nil)[0].InsertText)
	copiedSrc := body.Get(1).(*yjs.YXmlElement).GetAttribute("src").(string)
	require.Contains(t, copiedSrc, "/api/files/")
	copiedImage, err := uuid.Parse(strings.TrimPrefix(copiedSrc, "/api/files/"))
	require.NoError(t, err)
	require.NotEqual(t, image, copiedImage)
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM file f JOIN file src ON src.id=$1 AND f.content_hash=src.content_hash
WHERE f.id=$2 AND f.owner_entity_id=$3 AND src.owner_entity_id=$4`, image, copiedImage, document, memo))
}

func (f *captureFixture) contentfulStandaloneBoard(t *testing.T) (uuid.UUID, uuid.UUID) {
	t.Helper()
	id := f.document(t, f.space, "Standalone source", "excalidraw", "standalone")
	var bucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT entity_bucket($1)`, id).Scan(&bucket))
	image, err := f.files.store(t.Context(), bucket, f.admin, &id, "board-image.png", "image/png", []byte("board image"))
	require.NoError(t, err)
	snapshot := yjs.NewDoc("source board")
	snapshot.GetMap("files").Set("image", image.String())
	data, err := yjs.EncodeStateAsUpdateV2(snapshot, nil)
	require.NoError(t, err)
	f.content(t, id, "board.yjs", "application/octet-stream", data)
	return id, image
}

func residueBlueprint(kind string, data map[string]any) map[string]any {
	return map[string]any{"v": 1, "root": "root",
		"nodes":      []any{map[string]any{"key": "root", "parent": nil, "type": kind, "profile": map[string]any{"display_name": "Wire body"}, "attributes": []any{}, "data": data}},
		"choiceSets": []any{}, "labels": []any{}, "references": []any{}, "files": []any{}, "links": []any{}, "defaults": []any{},
		"assets": map[string]any{}, "artifacts": map[string]any{}, "bindings": map[string]any{"assets": map[string]any{}, "documents": map[string]any{}}}
}

func TestTemplateResidueBlueprint(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newCaptureFixture(t)
	desc := residueBlueprint("post", map[string]any{"content_kind": "text", "settings": map[string]any{}, "response_policy": map[string]any{}})
	imageDigest := fmt.Sprintf("%x", sha256.Sum256([]byte("png bytes")))
	desc["assets"] = map[string]any{imageDigest: map[string]any{"digest": imageDigest, "size": len("png bytes")}}
	bindings := desc["bindings"].(map[string]any)
	bindings["assets"] = map[string]any{imageDigest: "/api/files/" + f.asset.String()}
	desc["links"] = []any{map[string]any{"owner": "root", "role": "reference", "uri": "blueprint-asset://" + imageDigest, "asset": imageDigest, "sort_order": 0}}
	desc["files"] = []any{map[string]any{"owner": "root", "asset": imageDigest, "role": "attachment", "display_name": "Original illustration"}}
	desc["references"] = []any{map[string]any{"owner": "root", "role": "curated", "target": map[string]any{"external": uuid.New()}, "sort_order": 0}}
	args := map[string]any{"scope": f.space, "kind": "POST", "blueprint": desc}
	baseFiles := f.count(t, `SELECT count(*) FROM file`)
	made := f.writeTemplate(t, f.admin, residueCreate, args)
	require.Empty(t, made.Codes, made.Messages)
	require.Len(t, made.Omissions, 1)
	require.Equal(t, "references[0]", made.Omissions[0].Path)
	require.Equal(t, "REFERENCE_UNAVAILABLE", made.Omissions[0].Code)
	require.Equal(t, baseFiles+2, f.count(t, `SELECT count(*) FROM file`), "one Link and one attachment, with no orphan copy")

	assertCopy := func(template uuid.UUID) {
		t.Helper()
		require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity e
JOIN link l ON l.owner_entity_id=e.id JOIN file copy ON copy.id=l.file_id JOIN file source ON source.id=$2
WHERE e.parent_id=$1 AND copy.id<>source.id AND copy.owner_entity_id=e.id AND copy.content_hash=source.content_hash
AND l.uri='/api/files/'||copy.id::text`, template, f.asset))
		require.Equal(t, 2, f.count(t, `SELECT count(*) FROM entity e JOIN file cp ON cp.owner_entity_id=e.id
JOIN file src ON src.id=$2 AND src.content_hash=cp.content_hash WHERE e.parent_id=$1 AND cp.id<>src.id`, template, f.asset))
	}
	assertCopy(made.ID)
	before := f.text(t, `SELECT id::text FROM entity WHERE parent_id=$1 AND entity_type='post'`, made.ID)
	const update = `mutation($id:UUID!,$blueprint:JSON!,$about:UpdateAboutInput){result:updateTemplate(input:{id:$id,blueprint:$blueprint,about:$about}){
 node{id} omissions{path code}
 }}`
	const counts = `SELECT count(*) FROM outbox WHERE kind='entity.changed.v1' AND aggregate_id=$1`
	const title = `SELECT display_name FROM profile WHERE entity_id=$1`
	factsBefore := f.count(t, counts, made.ID)
	originalTitle := f.text(t, title, made.ID)
	const changedTitle = "Renamed during blueprint replacement"
	var bucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT entity_bucket($1)`, f.space).Scan(&bucket))
	denied, err := f.files.store(t.Context(), bucket, f.outsider, nil, "private.png", "image/png", []byte("png bytes"))
	require.NoError(t, err)
	bindings["assets"] = map[string]any{imageDigest: "/api/files/" + denied.String()}
	refused := f.writeTemplate(t, f.admin, update, map[string]any{"id": made.ID, "blueprint": desc, "about": map[string]any{"displayName": changedTitle}})
	require.Equal(t, []string{"NOT_FOUND"}, refused.Codes, refused.Messages)
	require.Equal(t, factsBefore, f.count(t, counts, made.ID))
	require.Equal(t, originalTitle, f.text(t, title, made.ID))
	require.Equal(t, before, f.text(t, `SELECT id::text FROM entity WHERE parent_id=$1 AND entity_type='post'`, made.ID))
	assertCopy(made.ID)
	bindings["assets"] = map[string]any{imageDigest: "/api/files/" + f.asset.String()}
	updated := f.writeTemplate(t, f.admin, update, map[string]any{"id": made.ID, "blueprint": desc, "about": map[string]any{"displayName": changedTitle}})
	require.Empty(t, updated.Codes, updated.Messages)
	require.Equal(t, made.ID, updated.ID)
	require.Equal(t, factsBefore+1, f.count(t, counts, made.ID))
	require.Equal(t, changedTitle, f.text(t, title, made.ID))
	require.NotEqual(t, before, f.text(t, `SELECT id::text FROM entity WHERE parent_id=$1 AND entity_type='post'`, made.ID))
	assertCopy(made.ID)
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range cap(samples) {
		updated := f.writeTemplate(t, f.admin, update, map[string]any{"id": made.ID, "blueprint": desc})
		require.Empty(t, updated.Codes, updated.Messages)
		samples = append(samples, updated.Budget)
	}
	require.Equal(t, factsBefore+1, f.count(t, counts, made.ID))
	testkit.AssertBudget(t, update, "replace a Post template with two files and an omitted external reference", samples)
}

func TestTemplateResidueOfficeBlueprint(t *testing.T) {
	t.Parallel()
	f := newCaptureFixture(t)
	const office = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	bytes := []byte("Blueprint Office bytes")
	source := f.content(t, f.office, "portable.docx", office, bytes)
	digest := fmt.Sprintf("%x", sha256.Sum256(bytes))
	document := residueBlueprint("document", map[string]any{"engine": "wopi", "doc_type": "office_text", "role": "content", "has_content": true})
	node := document["nodes"].([]any)[0].(map[string]any)
	node["key"], node["parent"] = "framing", "root"
	post := residueBlueprint("post", map[string]any{"content_kind": "document", "settings": map[string]any{}, "response_policy": map[string]any{}})
	post["nodes"] = append(post["nodes"].([]any), node)
	post["assets"] = map[string]any{digest: map[string]any{"digest": digest, "size": len(bytes)}}
	post["artifacts"] = map[string]any{"framing": map[string]any{"asset": digest, "engine": "wopi", "format": office, "format_version": 1, "assets": []string{}}}
	post["bindings"].(map[string]any)["assets"] = map[string]any{digest: "/api/files/" + source.String()}
	made := f.writeTemplate(t, f.admin, residueCreate, map[string]any{"scope": f.space, "kind": "POST", "blueprint": post})
	require.Empty(t, made.Codes, made.Messages)
	body, file, actual := f.bodyDocument(t, made.ID, "Wire body")
	require.Equal(t, sha256.Sum256(bytes), [sha256.Size]byte(actual))
	require.NotEqual(t, source, file)
	require.Equal(t, body.String(), f.text(t, `SELECT owner_entity_id::text FROM file WHERE id=$1`, file))
}

func TestTemplateResidueSpaceBlueprint(t *testing.T) {
	t.Parallel()
	f := newCaptureFixture(t)
	board, image := f.contentfulStandaloneBoard(t)
	var snapshot uuid.UUID
	var digest string
	var size int64
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT f.id,encode(f.content_hash,'hex'),f.size FROM document d JOIN file f ON f.id=d.content_file_id WHERE d.id=$1`, board).
		Scan(&snapshot, &digest, &size))
	imageDigest := fmt.Sprintf("%x", sha256.Sum256([]byte("board image")))
	spaceData := func(stage string, order int) map[string]any {
		return map[string]any{"settings": map[string]any{}, "parent_rights_policy": "inherit", "current_stage": stage, "sort_order": order}
	}
	blueprint := residueBlueprint("space", spaceData("root-stage", 0))
	add := func(key, parent, kind string, data map[string]any) {
		t.Helper()
		node := residueBlueprint(kind, data)["nodes"].([]any)[0].(map[string]any)
		node["key"], node["parent"] = key, parent
		blueprint["nodes"] = append(blueprint["nodes"].([]any), node)
	}
	add("child", "root", "space", spaceData("child-stage", 17))
	add("post", "child", "post", map[string]any{"content_kind": "document", "stage": "child-stage", "sort_order": 9,
		"settings": map[string]any{}, "response_policy": map[string]any{}})
	add("drawing", "post", "document", map[string]any{"doc_type": "excalidraw", "engine": "yjs", "role": "content", "has_content": true})
	set := func(owner, title string) map[string]any {
		return map[string]any{"key": owner + "-stages", "owner": owner, "type": "core.stage", "name": "default", "settings": map[string]any{},
			"values": []any{map[string]any{"key": owner + "-stage", "value": title, "sort_order": 0, "settings": map[string]any{}}}}
	}
	blueprint["choiceSets"] = []any{set("root", "Root phase"), set("child", "Child phase")}
	blueprint["assets"] = map[string]any{
		digest:      map[string]any{"digest": digest, "size": size},
		imageDigest: map[string]any{"digest": imageDigest, "size": len("board image")},
	}
	blueprint["artifacts"] = map[string]any{"drawing": map[string]any{"asset": digest, "engine": "yjs", "format": "application/octet-stream",
		"format_version": 1, "assets": []string{imageDigest}}}
	blueprint["bindings"].(map[string]any)["assets"] = map[string]any{digest: "/api/files/" + snapshot.String(), imageDigest: "/api/files/" + image.String()}
	defaultPost := f.writeTemplate(t, f.admin, residueCreate, map[string]any{"scope": f.space, "kind": "POST", "source": f.post})
	require.Empty(t, defaultPost.Codes, defaultPost.Messages)
	blueprint["stage_defaults"] = []any{map[string]any{"stage": "child-stage", "target": defaultPost.ID.String()}}
	child := blueprint["nodes"].([]any)[1].(map[string]any)
	child["profile"].(map[string]any)["description"] = "![Hero](blueprint-asset://" + imageDigest + ")"
	child["data"].(map[string]any)["settings"] = map[string]any{"form": map[string]any{"instructions": "blueprint-asset://" + imageDigest}}
	args := map[string]any{"scope": f.space, "kind": "SPACE", "blueprint": blueprint}
	missing := f.writeTemplate(t, f.admin, residueCreate, args)
	require.Equal(t, []string{"VALIDATION"}, missing.Codes, missing.Messages)
	args["settings"] = map[string]any{"level": 1}
	blueprint["stage_defaults"] = []any{map[string]any{"owner": "ghost", "stage": "child-stage", "target": defaultPost.ID.String()}}
	unknownOwner := f.writeTemplate(t, f.admin, residueCreate, args)
	require.Equal(t, []string{"VALIDATION"}, unknownOwner.Codes, unknownOwner.Messages)
	blueprint["stage_defaults"] = []any{map[string]any{"stage": "child-stage", "target": defaultPost.ID.String()}}
	child["profile"].(map[string]any)["description"] = fmt.Sprintf("![Hero](blueprint-asset://%064d)", 0)
	unbound := f.writeTemplate(t, f.admin, residueCreate, args)
	require.Equal(t, []string{"VALIDATION"}, unbound.Codes, unbound.Messages)
	child["profile"].(map[string]any)["description"] = "![Hero](blueprint-asset://" + imageDigest + ")"
	created := f.writeTemplate(t, f.admin, residueCreate, args)
	require.Empty(t, created.Codes, created.Messages)
	require.Equal(t, "1", f.text(t, `SELECT settings->>'level' FROM template WHERE id=$1`, created.ID))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity root JOIN entity child ON child.parent_id=root.id
 JOIN space s ON s.id=child.id AND s.sort_order=17 JOIN entity p ON p.parent_id=child.id
 JOIN post post ON post.id=p.id AND post.sort_order=9 JOIN choice c ON c.id=post.stage_id
 WHERE root.parent_id=$1 AND c.value='Child phase' AND c.id=s.current_stage_id`, created.ID))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM stage_template_default td
 JOIN choice c ON c.id=td.stage_id JOIN choice_set cs ON cs.id=c.choice_set_id
 JOIN entity child ON child.id=cs.owner_entity_id JOIN entity root ON root.id=child.parent_id
 WHERE root.parent_id=$1 AND c.value='Child phase' AND td.template_id=$2`, created.ID, defaultPost.ID))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM entity child JOIN entity root ON root.id=child.parent_id
 JOIN space s ON s.id=child.id JOIN profile p ON p.entity_id=child.id JOIN file file ON file.owner_entity_id=child.id
 WHERE root.parent_id=$1 AND file.id<>$2 AND p.description='![Hero](/api/files/'||file.id::text||')'
 AND s.settings#>>'{form,instructions}'='/api/files/'||file.id::text`, created.ID, image))
	newBoard, _, copiedDigest := f.bodyDocument(t, created.ID, "Wire body")
	copied, err := f.files.ReadBlob(t.Context(), [sha256.Size]byte(copiedDigest), 0)
	require.NoError(t, err)
	doc := yjs.NewDoc("copied nested drawing")
	require.NoError(t, yjs.ApplyUpdateV2(doc, copied, nil))
	newImage := uuid.MustParse(doc.GetMap("files").Get("image").(string))
	require.NotEqual(t, newImage, image)
	require.Equal(t, newBoard.String(), f.text(t, `SELECT owner_entity_id::text FROM file WHERE id=$1`, newImage))
	const update = `mutation($id:UUID!,$blueprint:JSON!){result:updateTemplate(input:{id:$id,blueprint:$blueprint}){node{id}}}`
	f.files.mu.Lock()
	f.files.between = func() {
		_, err := f.pool.Exec(t.Context(), `UPDATE file SET name='changed source.png',content_hash=(SELECT content_hash FROM file WHERE id=$2),
 size=(SELECT size FROM file WHERE id=$2) WHERE id=$1`, image, f.asset)
		require.NoError(t, err)
	}
	f.files.mu.Unlock()
	refused := f.writeTemplate(t, f.admin, update, map[string]any{"id": created.ID, "blueprint": blueprint})
	require.NotEmpty(t, refused.Codes, refused.Messages)
	kept, _, _ := f.bodyDocument(t, created.ID, "Wire body")
	require.Equal(t, newBoard, kept)
}
