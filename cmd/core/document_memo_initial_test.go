package main

import (
	"bytes"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestCreateMemoWithInitialMarkdownOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	var fixture atomic.Pointer[documentFixture]
	var encoded, previewed atomic.Int32
	peer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, 2, r.ProtoMajor)
		switch r.URL.Path {
		case "/internal/memos/initial-state":
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Contains(t, string(body), "# Initial text")
			encoded.Add(1)
			_, destinations, _ := strings.Cut(string(body), "![](")
			locator, _, _ := strings.Cut(destinations, ")")
			require.True(t, strings.HasPrefix(locator, "/api/files/"))
			_, err = w.Write(encodePostCopySnapshot(t, true, []string{locator, "https://example.test/asset"}))
			require.NoError(t, err)
		default:
			id := uuid.MustParse(strings.Split(r.URL.Path, "/")[3])
			var content uuid.UUID
			require.NoError(t, fixture.Load().serving.QueryRow(r.Context(), `SELECT content_file_id FROM document WHERE id=$1`, id).Scan(&content))
			require.NotEqual(t, uuid.Nil, content)
			previewed.Add(1)
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	peer.Config.Protocols = new(http.Protocols)
	peer.Config.Protocols.SetUnencryptedHTTP2(true)
	peer.Start()
	t.Cleanup(peer.Close)
	t.Setenv("COLLAB_EDIT_URL", peer.URL)
	f := newDocumentFixture(t)
	fixture.Store(f)
	files.bind(t, f.pool)
	files.outsideTx.Store(f.serving)
	postControlsStage(t, f)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})

	var data bytes.Buffer
	require.NoError(t, png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	imageID, err := f.documents.Files.Ingest(ctx, app.InternalFileCreate{Bucket: f.space, Creator: f.admin,
		Name: "upload.png", MIME: "image/png", Temporary: true}, data.Bytes())
	require.NoError(t, err)
	var privateBucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT entity_bucket($1)`, f.outsider).Scan(&privateBucket))
	privateID, err := f.documents.Files.Ingest(ctx, app.InternalFileCreate{Bucket: privateBucket, Creator: f.outsider,
		Name: "private.png", MIME: "image/png", Temporary: true}, data.Bytes())
	require.NoError(t, err)
	link := "/api/files/" + imageID.String()
	missing := "/api/files/" + uuid.NewString()
	external := "https://example.test/asset"
	private := "/api/files/" + privateID.String()
	input := map[string]any{"parent": f.space, "docType": "RICHTEXT", "displayName": "Initial memo", "draft": true, "draftPurpose": "CALLOUT_DRAFT",
		"initialMarkdown": "# Initial text\n![](" + link + ") ![](" + missing + ") ![](" + external + ") ![](" + private + ")"}
	_, codes := f.createDocument(t, f.outsider, input)
	require.Equal(t, []string{"NOT_FOUND"}, codes)
	require.Zero(t, encoded.Load())
	require.Zero(t, previewed.Load())
	require.EqualValues(t, 2, files.creates.Load())

	_, codes = f.createDocument(t, f.admin, input)
	require.Equal(t, []string{"VALIDATION"}, codes)
	require.Zero(t, encoded.Load(), "unavailable file references are refused before encoding")
	input["initialMarkdown"] = "# Initial text\n![](" + link + ") ![](" + external + ")"
	files.refuse.Store(http.StatusServiceUnavailable)
	_, codes = f.createDocument(t, f.admin, input)
	require.Equal(t, []string{"UNAVAILABLE"}, codes)
	require.EqualValues(t, 1, encoded.Load())
	require.Zero(t, previewed.Load())
	var count int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM profile WHERE display_name='Initial memo'`).Scan(&count))
	require.Zero(t, count)
	files.refuse.Store(0)

	memo, codes := f.createDocument(t, f.admin, input)
	require.Empty(t, codes)
	var changed int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='entity.changed.v1' AND aggregate_id=$1`, memo).Scan(&changed))
	require.Equal(t, 1, changed, "the staged creation tells search once, from the write that creates the memo")
	require.EqualValues(t, 2, encoded.Load())
	require.EqualValues(t, 1, previewed.Load())
	_, persisted := readPostCopySnapshot(t, f, ctx, memo)
	images := decodePostCopySnapshot(t, true, persisted, 2)
	require.Equal(t, []string{external}, images[1:])
	managed := uuid.MustParse(strings.TrimPrefix(images[0], "/api/files/"))
	require.NotEqual(t, imageID, managed)
	var owned bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM file WHERE id=$1 AND owner_entity_id=$2)`, managed, memo).Scan(&owned))
	require.True(t, owned)

	blueprint := postControlsBlueprint("document", "Seeded framing", map[string]any{}, nil)
	blueprint["nodes"] = append(blueprint["nodes"].([]any),
		map[string]any{"key": "body", "parent": "post", "type": "document", "role": "CONTENT", "adopt": memo})
	post, codes := postControlsCreate(t, f, f.admin, f.space, blueprint)
	require.Empty(t, codes)
	var parent uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, memo).Scan(&parent))
	require.Equal(t, post, parent)
}
