package main

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// TestResponseDocumentStartsFromThePostsResponseDefaultsOverHTTP creates document responses with the blueprint the web
// client sends (a new, blank content document) as a plain member of the space: under a post with a response-default
// whiteboard the response's whiteboard is a copy of it, under a post with a default description the response's memo starts
// with that text, under a post without defaults both start blank, and an adopted draft keeps its own content.
func TestResponseDocumentStartsFromThePostsResponseDefaultsOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	const defaultText = "# Default text"
	memoState := encodePostCopySnapshot(t, true, []string{"https://example.test/default.png"})
	var encoded atomic.Int32
	var duringEncode atomic.Pointer[func()]
	peer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/memos/initial-state" {
			w.WriteHeader(http.StatusAccepted) // the preview of a document that has content
			return
		}
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, defaultText, string(body))
		encoded.Add(1)
		if hook := duringEncode.Swap(nil); hook != nil {
			(*hook)()
		}
		_, err = w.Write(memoState)
		require.NoError(t, err)
	}))
	peer.Config.Protocols = new(http.Protocols)
	peer.Config.Protocols.SetUnencryptedHTTP2(true)
	peer.Start()
	t.Cleanup(peer.Close)
	t.Setenv("COLLAB_EDIT_URL", peer.URL)
	var beforeSource atomic.Pointer[func()]
	f := newDocumentFixture(t, beforeSourceRead{&beforeSource})
	files.bind(t, f.pool)
	files.outsideTx.Store(f.serving)
	postControlsStage(t, f)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})

	var pixel bytes.Buffer
	require.NoError(t, png.Encode(&pixel, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	sourceImage, err := f.documents.Files.Ingest(ctx, app.InternalFileCreate{Bucket: f.whiteboard, Creator: f.admin,
		Name: "default.png", MIME: "image/png"}, pixel.Bytes())
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.whiteboard, sourceImage)
	require.NoError(t, err)
	storePostCopySnapshot(t, f, ctx, f.whiteboard, encodePostCopySnapshot(t, false, []string{sourceImage.String()}))
	boardDefault, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": f.space, "sourceDocument": f.whiteboard, "docType": "EXCALIDRAW", "draft": true, "draftPurpose": "CALLOUT_DRAFT",
	})
	require.Empty(t, codes)
	defaultFile, defaultBytes := readPostCopySnapshot(t, f, ctx, boardDefault)
	defaultImage := decodePostCopySnapshot(t, false, defaultBytes, 1)[0]

	callout := func(name string, defaults map[string]any, nodes ...any) uuid.UUID {
		blueprint := postControlsBlueprint("text", name, map[string]any{"response_kind": "document", "response_defaults": defaults,
			"response_policy": map[string]any{"who": "members", "accept_new": true, "allowed_document_types": []string{"excalidraw", "richtext"}}}, nil)
		blueprint["nodes"] = append(blueprint["nodes"].([]any), nodes...)
		id, codes := postControlsCreate(t, f, f.admin, f.space, blueprint)
		require.Empty(t, codes)
		return id
	}
	withDefaults := callout("Callout with defaults", map[string]any{"description": defaultText},
		map[string]any{"key": "default", "parent": "post", "type": "document", "role": "RESPONSE_DEFAULT", "adopt": boardDefault})
	withoutDefaults := callout("Callout without defaults", map[string]any{})

	// The web client's documentResponseBlueprint: the response post and its content document, new or an adopted draft.
	attempt := func(actor, parent uuid.UUID, name string, document any) (uuid.UUID, []string) {
		node := map[string]any{"key": "d", "parent": "p", "type": "document"}
		if draft, adopts := document.(uuid.UUID); adopts {
			node["role"], node["adopt"] = "CONTENT", draft
		} else {
			node["profile"], node["attributes"] = map[string]any{"display_name": name}, []any{}
			node["data"] = map[string]any{"doc_type": document, "engine": "yjs", "role": "content", "has_content": false}
		}
		blueprint := map[string]any{"v": 1, "root": "p", "nodes": []any{
			map[string]any{"key": "p", "parent": nil, "type": "post", "profile": map[string]any{"display_name": name},
				"data": map[string]any{"content_kind": "document"}, "attributes": []any{}}, node},
			"choiceSets": []any{}, "labels": []any{}, "references": []any{}, "links": []any{}, "defaults": []any{}, "files": []any{},
			"assets": map[string]any{}, "artifacts": map[string]any{}, "bindings": map[string]any{"assets": map[string]any{}, "documents": map[string]any{}}}
		return postControlsCreate(t, f, actor, parent, blueprint)
	}
	respond := func(actor, parent uuid.UUID, name string, document any) (response, content uuid.UUID) {
		response, codes := attempt(actor, parent, name, document)
		require.Empty(t, codes, name)
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT d.id FROM document d JOIN entity e USING(id)
 WHERE e.parent_id=$1 AND d.role='content'`, response).Scan(&content))
		return response, content
	}
	blank := func(document uuid.UUID) bool {
		var blank bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT content_file_id IS NULL FROM document WHERE id=$1`, document).Scan(&blank))
		return blank
	}

	_, board := respond(f.member, withDefaults, "Member board", "excalidraw")
	boardFile, boardBytes := readPostCopySnapshot(t, f, ctx, board)
	require.NotEqual(t, defaultFile, boardFile)
	boardImage := decodePostCopySnapshot(t, false, boardBytes, 1)[0]
	require.NotEqual(t, defaultImage, boardImage)
	require.Equal(t, defaultBytes, bytes.ReplaceAll(boardBytes, []byte(boardImage), []byte(defaultImage)),
		"the response's whiteboard is the response default with its image under a new file id")
	var owned, sameBlob bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.owner_entity_id=$1,a.content_hash=b.content_hash FROM file a, file b WHERE a.id=$2 AND b.id=$3`,
		board, boardImage, defaultImage).Scan(&owned, &sameBlob))
	require.True(t, owned)
	require.True(t, sameBlob)
	require.Equal(t, "Member board", f.displayName(t, board))
	stillFile, stillBytes := readPostCopySnapshot(t, f, ctx, boardDefault)
	require.Equal(t, defaultFile, stillFile)
	require.Equal(t, defaultBytes, stillBytes)

	memoResponse, memo := respond(f.member, withDefaults, "Member memo", "richtext")
	require.EqualValues(t, 1, encoded.Load())
	_, memoBytes := readPostCopySnapshot(t, f, ctx, memo)
	require.Equal(t, memoState, memoBytes, "the response's memo starts with the default description")
	var description string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT description FROM profile WHERE entity_id=$1`, memoResponse).Scan(&description))
	require.Equal(t, defaultText, description, "the response post keeps taking the default description")

	_, plainBoard := respond(f.member, withoutDefaults, "Blank board", "excalidraw")
	_, plainMemo := respond(f.member, withoutDefaults, "Blank memo", "richtext")
	require.True(t, blank(plainBoard))
	require.True(t, blank(plainMemo))
	require.EqualValues(t, 1, encoded.Load())

	draft, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": f.space, "displayName": "Own board", "docType": "EXCALIDRAW", "draft": true, "draftPurpose": "CALLOUT_DRAFT",
	})
	require.Empty(t, codes)
	_, adopted := respond(f.admin, withDefaults, "Adopted board", draft)
	require.Equal(t, draft, adopted)
	require.True(t, blank(adopted), "an adopted draft keeps its own content")

	// The default changes after the response was prepared: the write rechecks it and refuses the copy.
	exec := func(query string, args ...any) {
		_, err := f.pool.Exec(ctx, query, args...)
		assert.NoError(t, err)
	}
	move := func(parent uuid.UUID) { exec(`UPDATE entity SET parent_id=$2 WHERE id=$1`, boardDefault, parent) }
	setDraft := func(post uuid.UUID, state string) {
		exec(`INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) VALUES($1,'post','draft_filter',ROW('string',NULL,NULL,$2::text)::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=excluded.value`, post, state)
	}
	// The unreadable default is also refused by the content file's own READ check, which follows the same document; the other
	// two fail without the recheck.
	for _, c := range []struct {
		name, code string
		change     func()
	}{
		{"unreadable", "NOT_FOUND", func() { setDraft(withoutDefaults, "draft"); move(withoutDefaults) }},
		{"left the slot", "CONFLICT", func() { move(withoutDefaults) }},
		{"other content file", "CONFLICT", func() {
			exec(`UPDATE document SET content_file_id=$2 WHERE id=$1`, boardDefault, boardFile)
		}},
	} {
		files.beforeCreate.Store(&c.change)
		response, codes := attempt(f.member, withDefaults, "Refused "+c.name, "excalidraw")
		files.beforeCreate.Store(nil)
		require.Equal(t, []string{c.code}, codes, c.name)
		require.Equal(t, uuid.Nil, response, c.name)
		setDraft(withoutDefaults, "published")
		move(withDefaults)
		exec(`UPDATE document SET content_file_id=$2 WHERE id=$1`, boardDefault, defaultFile)
	}

	// The default's content is cleared between the slot read and the source read of the preparation.
	clearContent := func() { exec(`UPDATE document SET content_file_id=NULL WHERE id=$1`, boardDefault) }
	beforeSource.Store(&clearContent)
	response, codes := attempt(f.member, withDefaults, "Refused cleared content", "excalidraw")
	require.Equal(t, []string{"CONFLICT"}, codes)
	require.Equal(t, uuid.Nil, response)
	exec(`UPDATE document SET content_file_id=$2 WHERE id=$1`, boardDefault, defaultFile)

	// The default description changes while the memo is being encoded: the memo and the response description would differ.
	setText := func(text string) {
		exec(`UPDATE post SET response_defaults=jsonb_set(response_defaults,'{description}',to_jsonb($2::text)) WHERE id=$1`, withDefaults, text)
	}
	edit := func() { setText("Changed text") }
	duringEncode.Store(&edit)
	response, codes = attempt(f.member, withDefaults, "Refused changed description", "richtext")
	require.Equal(t, []string{"CONFLICT"}, codes)
	require.Equal(t, uuid.Nil, response)
	setText(defaultText)
	respond(f.member, withDefaults, "Member memo after the refusal", "richtext")
	respond(f.member, withDefaults, "Member board after the refusals", "excalidraw")
}

// beforeSourceRead runs the hook once, just ahead of the next read of a source document. The hook runs inside the tracer on
// the connection of an open transaction, so it must write through a pool of its own, never the serving one.
type beforeSourceRead struct{ hook *atomic.Pointer[func()] }

func (b beforeSourceRead) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(q.SQL, "-- name: DocumentCopySource ") {
		if hook := b.hook.Swap(nil); hook != nil {
			(*hook)()
		}
	}
	return ctx
}

func (beforeSourceRead) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
