package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
)

func TestMCPImportWhiteboardMaterializesAssetsBeforeSubmit(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	faults := &mcpImportTrace{}
	f := newDocumentFixture(t, faults)
	files.bind(t, f.pool)
	files.outsideTx.Store(f.serving)
	ctx := t.Context()
	other := f.uploaded(t, f.publicBoard, f.admin, "image/png", "cross-bucket image")
	local := f.uploaded(t, f.whiteboard, f.admin, "image/png", "owned image")
	_, err := f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1,attachment_state='attached' WHERE id=$2`, f.whiteboard, local)
	require.NoError(t, err)
	var imageBytes bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.White)
	require.NoError(t, png.Encode(&imageBytes, img))
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(imageBytes.Bytes())
	var submitCount atomic.Int32
	var lost, aborted atomic.Bool
	var request atomic.Pointer[app.WhiteboardEdit]
	peer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, 2, r.ProtoMajor)
		assert.Equal(t, "/internal/whiteboards/"+f.whiteboard.String()+"/edit", r.URL.Path)
		assert.Empty(t, r.Header.Get("Authorization"))
		var edit app.WhiteboardEdit
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&edit)) {
			return
		}
		request.Store(&edit)
		submitCount.Add(1)
		if lost.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if aborted.Load() {
			panic(http.ErrAbortHandler)
		}
		ids := []app.WhiteboardElementID{"new-imported-id"}
		assert.NoError(t, json.NewEncoder(w).Encode(app.WhiteboardEditResult{Outcome: app.WhiteboardEditSuccess,
			AddedElementIDs: ids, Summary: []app.WhiteboardOperationResult{{Op: "importScene", ElementIDs: ids}}}))
	}))
	peer.Config.Protocols = new(http.Protocols)
	peer.Config.Protocols.SetUnencryptedHTTP2(true)
	peer.Start()
	t.Cleanup(peer.Close)
	deps := spacesRouterFixture(t)
	deps.cfg.DocumentOpen.CollabEditURL = peer.URL
	deps.mcp = mcpHandler(deps.cfg, middleware.AuthConfig{Bearer: mcpTestBearer{"import-admin": f.admin, "import-member": f.member},
		Resolve: func(_ context.Context, id, _ uuid.UUID) (app.ActorContext, error) {
			return app.ActorContext{Requester: id, Effective: id}, nil
		}}, f.store, f.services.Services, deps.logger)
	router, err := buildRouter(ctx, deps)
	require.NoError(t, err)
	schema := mountedMCPOutput(t, discoverMCPTools(t, router, "import-admin", ""), "import_whiteboard_scene")
	invoke := func(actor string, board uuid.UUID, scene map[string]any, sourceFiles any) string {
		t.Helper()
		input := map[string]any{"whiteboardId": board, "scene": scene}
		if sourceFiles != nil {
			input["sourceFiles"] = sourceFiles
		}
		wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "import_whiteboard_scene", "arguments": input}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, httpadapter.MCPRoute, bytes.NewReader(wire))
		req.Header.Set("Authorization", "Bearer "+actor)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var response struct {
			Result struct {
				Content           []struct{ Text string }
				IsError           bool
				StructuredContent json.RawMessage
			}
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &response))
		require.Len(t, response.Result.Content, 1, res.Body.String())
		if !response.Result.IsError {
			assertMCPStructuredResult(t, schema, response.Result.Content[0].Text, response.Result.StructuredContent)
		}
		return response.Result.Content[0].Text
	}
	scene := map[string]any{"type": "excalidraw", "version": 2, "elements": []map[string]any{
		mcpImportElement("other", "image", "a0", "logical-other"),
		mcpImportElement("local", "image", "a1", "logical-local"),
		mcpImportElement("inline", "image", "a2", "embedded"),
	}, "files": map[string]any{"embedded": map[string]any{"id": "embedded", "mimeType": "image/png", "dataURL": dataURL}}}
	sources := map[string]any{"logical-other": map[string]any{"fileID": other}, "logical-local": map[string]any{"fileID": local}}
	sceneFor := func(element map[string]any, files any) map[string]any {
		return map[string]any{"type": "excalidraw", "version": 2, "elements": []map[string]any{element}, "files": files}
	}
	embedded := mcpImportElement("inline", "image", "a0", "embedded")
	rectangle := mcpImportElement("rectangle", "rectangle", "a0", "")
	deleted := mcpImportElement("tombstone", "rectangle", "a0", "")
	deleted["isDeleted"] = true
	malformed := mcpImportElement("malformed", "image", "a0", "embedded")
	malformed["width"] = -1
	missingKey := mcpImportElement("no-file", "image", "a0", "")
	missingKey["fileId"] = nil

	for _, invalid := range []struct {
		name    string
		scene   map[string]any
		sources any
	}{
		{"source-files primitive", scene, false},
		{"unknown scene property", map[string]any{"type": "excalidraw", "version": 2, "owner": "other"}, nil},
		{"missing element type", sceneFor(map[string]any{"isDeleted": false}, map[string]any{}), nil},
		{"missing image key", sceneFor(missingKey, map[string]any{}), nil},
		{"only deleted elements", sceneFor(deleted, map[string]any{}), nil},
		{"unused logical map", sceneFor(rectangle, map[string]any{}), sources},
		{"no image source", sceneFor(embedded, map[string]any{}), nil},
		{"malformed geometry with valid image source", sceneFor(malformed, scene["files"]), nil},
		{"wrong embedded ID", sceneFor(embedded, map[string]any{"embedded": map[string]any{"id": "another", "mimeType": "image/png", "dataURL": dataURL}}), nil},
		{"remote image", sceneFor(embedded, map[string]any{"embedded": map[string]any{"id": "embedded", "mimeType": "image/png", "dataURL": "https://example.test/image"}}), nil},
		{"null metadata", sceneFor(embedded, map[string]any{"embedded": map[string]any{"id": "embedded", "mimeType": "image/png", "created": nil, "dataURL": dataURL}}), nil},
		{"missing data URL", sceneFor(embedded, map[string]any{"embedded": map[string]any{"id": "embedded", "mimeType": "image/png"}}), nil},
		{"logical and embedded", sceneFor(embedded, map[string]any{"embedded": map[string]any{"id": "embedded", "mimeType": "image/png", "dataURL": dataURL}}), map[string]any{"embedded": map[string]any{"fileID": local}}},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			require.Contains(t, invoke("import-admin", f.whiteboard, invalid.scene, invalid.sources), `"outcome":"invalid"`)
		})
	}
	require.Contains(t, invoke("import-admin", uuid.Nil, scene, sources), `"outcome":"invalid"`)
	for _, target := range []uuid.UUID{f.whiteboard, uuid.New()} {
		require.Contains(t, invoke("import-member", target, scene, sources), "[FORBIDDEN] Choose a target you can edit and a source you can read.")
	}
	bad := map[string]any{"logical-other": map[string]any{"fileID": uuid.New()}, "logical-local": map[string]any{"fileID": local}}
	require.Contains(t, invoke("import-admin", f.whiteboard, scene, bad), "[FORBIDDEN]")
	withoutEmbeds := sceneFor(mcpImportElement("other", "image", "a0", "logical-other"), map[string]any{})
	require.Contains(t, invoke("import-admin", f.whiteboard, withoutEmbeds, map[string]any{"logical-other": bad["logical-other"]}), "[FORBIDDEN]")
	wrongMIME := map[string]any{"logical-other": map[string]any{"fileID": f.content}}
	require.Contains(t, invoke("import-admin", f.whiteboard, withoutEmbeds, wrongMIME), `"outcome":"invalid"`)
	brokenRead := "WhiteboardImportAssets"
	faults.fail.Store(&brokenRead)
	require.Contains(t, invoke("import-admin", f.whiteboard, scene, sources), "[UNAVAILABLE]")
	faults.fail.Store(nil)
	require.Zero(t, files.creates.Load(), "admit all supplied files before staging an image")
	require.Zero(t, submitCount.Load())
	var maximum int64
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT max_file_size FROM storage_bucket WHERE entity_id=entity_bucket($1)`, f.whiteboard).Scan(&maximum))
	_, err = f.pool.Exec(ctx, `UPDATE storage_bucket SET max_file_size=1 WHERE entity_id=entity_bucket($1)`, f.whiteboard)
	require.NoError(t, err)
	tooLarge := invoke("import-admin", f.whiteboard, scene, sources)
	require.Contains(t, tooLarge, `"outcome":"invalid"`)
	require.Zero(t, files.creates.Load())
	require.Zero(t, submitCount.Load())
	// Another document in the same bucket still needs a new owned copy and its size check.
	_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.memo, local)
	require.NoError(t, err)
	localOnly := sceneFor(mcpImportElement("local", "image", "a0", "logical-local"), map[string]any{})
	require.Contains(t, invoke("import-admin", f.whiteboard, localOnly, map[string]any{"logical-local": sources["logical-local"]}), `"outcome":"invalid"`)
	require.Zero(t, submitCount.Load())
	_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.whiteboard, local)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE storage_bucket SET max_file_size=$2 WHERE entity_id=entity_bucket($1)`, f.whiteboard, maximum)
	require.NoError(t, err)
	faults.decisions.Store(0)
	faults.sourceBatches.Store(0)
	faults.copies.Store(0)
	otherOwner := f.uploaded(t, f.whiteboard, f.admin, "image/png", "same bucket, other owner")
	_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1,attachment_state='attached' WHERE id=$2`, f.memo, otherOwner)
	require.NoError(t, err)
	scene["elements"] = append(scene["elements"].([]map[string]any), mcpImportElement("same-bucket-other-owner", "image", "a3", "logical-same-bucket"))
	sources["logical-same-bucket"] = map[string]any{"fileID": otherOwner}
	result := invoke("import-admin", f.whiteboard, scene, sources)
	require.Contains(t, result, `"outcome":"durable-success"`)
	require.Contains(t, result, `"whiteboardId":"`+f.whiteboard.String()+`"`)
	require.NotContains(t, result, "appliedOperations")
	edit := request.Load()
	require.Equal(t, f.admin, edit.Actor)
	require.Empty(t, edit.Operations)
	require.NotNil(t, edit.Import)
	require.Len(t, edit.Import.TargetFileIDs, 4)
	require.Equal(t, local, edit.Import.TargetFileIDs["logical-local"])
	copied := edit.Import.TargetFileIDs["logical-other"]
	require.NotEqual(t, other, copied)
	sameBucketCopy := edit.Import.TargetFileIDs["logical-same-bucket"]
	require.NotEqual(t, otherOwner, sameBucketCopy)
	var sourcePreserved bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.owner_entity_id=$1 AND a.bucket_id=b.bucket_id AND a.content_hash=b.content_hash
	 FROM file a,file b WHERE a.id=$2 AND b.id=$3`, f.memo, otherOwner, sameBucketCopy).Scan(&sourcePreserved))
	require.True(t, sourcePreserved)
	for _, image := range edit.Import.TargetFileIDs {
		var attached bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT owner_entity_id=$1 AND bucket_id=entity_bucket($1) AND attachment_state='attached' AND mime='image/png' FROM file WHERE id=$2`, f.whiteboard, image).Scan(&attached))
		require.True(t, attached)
	}
	var sameBlob bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.content_hash=b.content_hash FROM file a,file b WHERE a.id=$1 AND b.id=$2`, other, copied).Scan(&sameBlob))
	require.True(t, sameBlob)
	require.EqualValues(t, 1, submitCount.Load())
	require.EqualValues(t, 1, files.creates.Load())
	require.EqualValues(t, 1, faults.decisions.Load())
	require.EqualValues(t, 2, faults.sourceBatches.Load(), "admit all sources before ingest and recheck in the attachment transaction")
	require.EqualValues(t, 1, faults.copies.Load())
	requireMCPAudit(t, f, "import_whiteboard_scene", &f.whiteboard, f.admin, f.admin, "self", "completed")

	name := "ReferenceAdmittedFiles"
	faults.fail.Store(&name)
	require.Contains(t, invoke("import-admin", f.whiteboard, scene, sources), "[UNAVAILABLE]")
	faults.fail.Store(nil)
	require.EqualValues(t, 1, submitCount.Load())
	var attachedFiles int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM file WHERE owner_entity_id=$1`, f.whiteboard).Scan(&attachedFiles))
	require.Equal(t, 4, attachedFiles, "the failed attachment rolls back the copied rows")
	brokenCopy := "CopyFiles"
	faults.fail.Store(&brokenCopy)
	require.Contains(t, invoke("import-admin", f.whiteboard, withoutEmbeds, map[string]any{"logical-other": sources["logical-other"]}), "[UNAVAILABLE]")
	faults.fail.Store(nil)
	files.refuse.Store(http.StatusRequestEntityTooLarge)
	require.Contains(t, invoke("import-admin", f.whiteboard, scene, sources), `"outcome":"invalid"`)
	files.refuse.Store(0)
	require.EqualValues(t, 1, submitCount.Load())

	lost.Store(true)
	indeterminate := invoke("import-admin", f.whiteboard, sceneFor(rectangle, map[string]any{}), nil)
	require.Contains(t, indeterminate, "indeterminate-after-go")
	require.Contains(t, indeterminate, "Read the target to check whether the change landed before submitting another write.")
	require.EqualValues(t, 2, submitCount.Load(), "a lost response never retries")
	lost.Store(false)
	aborted.Store(true)
	indeterminate = invoke("import-admin", f.whiteboard, sceneFor(rectangle, map[string]any{}), nil)
	require.Contains(t, indeterminate, "indeterminate-after-go")
	require.Contains(t, indeterminate, "Read the target to check whether the change landed before submitting another write.")
	require.EqualValues(t, 3, submitCount.Load(), "an aborted response never retries")
}

func mcpImportElement(id, kind, index, file string) map[string]any {
	element := map[string]any{
		"id": id, "type": kind, "index": index, "x": 1, "y": 2, "width": 20, "height": 10,
		"angle": 0, "strokeColor": "#000", "backgroundColor": "transparent", "fillStyle": "solid",
		"strokeWidth": 1, "strokeStyle": "solid", "roundness": nil, "roughness": 1, "opacity": 100,
		"seed": 2, "version": 1, "versionNonce": 1, "isDeleted": false, "groupIds": []string{},
		"frameId": nil, "boundElements": nil, "updated": 5, "link": nil, "locked": false,
	}
	if kind == "image" {
		element["fileId"], element["status"], element["scale"], element["crop"] = file, "saved", []int{1, 1}, nil
	}
	return element
}

type mcpImportTrace struct {
	fileFaults
	decisions, sourceBatches, copies atomic.Int32
}

func (t *mcpImportTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	switch {
	case strings.HasPrefix(data.SQL, "-- name: DecideAccess ") && slices.Contains(data.Args[0].([]string), "UPDATE_CONTENT"):
		t.decisions.Add(1)
	case strings.HasPrefix(data.SQL, "-- name: WhiteboardImportAssets "):
		t.sourceBatches.Add(1)
	case strings.HasPrefix(data.SQL, "-- name: CopyFiles "):
		t.copies.Add(1)
	}
	return t.fileFaults.TraceQueryStart(ctx, conn, data)
}
