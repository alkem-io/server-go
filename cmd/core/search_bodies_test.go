package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/search"
)

func TestSearchDocumentBodiesOverHTTP(t *testing.T) {
	t.Parallel()
	endpoint := config.IntegrationElasticsearchURL()
	require.NotEmpty(t, endpoint, "ELASTICSEARCH_URL required")
	index := newSearchIndex(t, endpoint, "search-bodies-"+uuid.NewString())
	var store *postgres.Store
	var system uuid.UUID
	f := newFileFixture(t, func(s *app.Services, st *postgres.Store) {
		s.Search.Index, store, system = index.Index, st, s.CoreServiceActor
	})
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: system, Effective: system})
	term := "savedbody" + strings.ReplaceAll(uuid.NewString(), "-", "")
	files := map[string]string{
		"office_text":   "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"office_sheet":  "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"office_slides": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
		"pdf":           "application/pdf",
	}
	var bucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT entity_bucket($1)", f.space).Scan(&bucket))
	kinds := []string{"richtext", "excalidraw", "office_text", "office_sheet", "office_slides", "pdf"}
	ids, paths := make(map[string]uuid.UUID), make(map[string]string)
	for _, kind := range kinds {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role) VALUES
 (create_entity_with_profile('document',$1,NULL,$2,NULL,NULL,$3,$4::authz_entity_kind),$4::authz_entity_kind,'content') RETURNING id`,
			f.post, "metadata"+kind, f.admin, kind).Scan(&id))
		ids[kind] = id
		switch kind {
		case "richtext":
			paths["/internal/memos/"+id.String()+"/markdown"] = kind
		case "excalidraw":
			paths["/internal/whiteboards/"+id.String()+"/search-text"] = kind
		default:
			file := f.upload(t, bucket, f.admin, files[kind], 0, 0)
			_, err := f.pool.Exec(ctx, "UPDATE document SET content_file_id=$2 WHERE id=$1", id, file)
			require.NoError(t, err)
			var hash []byte
			require.NoError(t, f.pool.QueryRow(ctx, "SELECT content_hash FROM file WHERE id=$1", file).Scan(&hash))
			paths["/internal/blob/"+hex.EncodeToString(hash)+"/search-text"] = kind
		}
	}
	var replyCode atomic.Int32
	replyCode.Store(http.StatusOK)
	reader := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := paths[r.URL.Path]
		if kind == "" || r.Method != http.MethodGet || r.URL.Query().Get("mime") != files[kind] {
			http.NotFound(w, r)
			return
		}
		if code := int(replyCode.Load()); kind == "richtext" && code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		name := strings.ReplaceAll(kind, "_", "")
		// Every body ends just under File's 1,000,000-character bound, far past the 32 KiB field bound.
		_, _ = io.WriteString(w, term+name+" "+strings.Repeat("filler ", 142_000)+term+"tail"+name)
	}))
	reader.Config.Protocols = new(http.Protocols)
	reader.Config.Protocols.SetUnencryptedHTTP2(true)
	reader.Start()
	t.Cleanup(reader.Close)
	log := zap.NewNop()
	decl, err := store.SearchDeclarations(ctx)
	require.NoError(t, err)
	worker := search.New(search.Deps{Index: index.Index, Store: store, Declarations: decl,
		QueueBackfill: func(ctx context.Context) error { return enqueueSearchReindex(ctx, store) },
		DocumentText:  search.DocumentTextReader(reader.URL, reader.URL, log)})
	require.NoError(t, worker.Handle(ctx, app.OutboxMessage{Kind: app.SearchReindexKind}))
	index.raw(ctx, http.MethodPost, "/_refresh")

	searchFor := func(t *testing.T, actor uuid.UUID, term string, expected *uuid.UUID) {
		t.Helper()
		answer := f.do(t, actor, bucketsDocument, map[string]any{"input": map[string]any{
			"terms": []string{term}, "categories": []string{"FRAMINGS"},
		}})
		require.Empty(t, answer.Errors)
		var data struct{ Search []searchedBucket }
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		require.Len(t, data.Search, 1)
		bucket := data.Search[0]
		if expected == nil {
			require.Empty(t, bucket.Hits)
			require.Equal(t, new(0), bucket.Total)
			require.Nil(t, bucket.Cursor)
			return
		}
		require.Len(t, bucket.Hits, 1)
		require.Equal(t, *expected, bucket.Hits[0].Node.ID)
	}
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			id := ids[kind]
			body := term + strings.ReplaceAll(kind, "_", "")
			searchFor(t, f.admin, body, &id)
			searchFor(t, f.outsider, body, nil)
			tail := term + "tail" + strings.ReplaceAll(kind, "_", "")
			if kind == "richtext" || kind == "excalidraw" {
				searchFor(t, f.admin, tail, nil)
			} else {
				searchFor(t, f.admin, tail, &id)
			}
		})
	}
	id := ids["richtext"]
	replyCode.Store(http.StatusBadGateway)
	failed, err := worker.Reconcile(ctx, []app.ReconcileTarget{{ID: id}})
	require.NoError(t, err)
	require.Empty(t, failed, "a failed source leaves metadata searchable")
	index.raw(ctx, http.MethodPost, "/_refresh")
	searchFor(t, f.admin, term+"richtext", nil)
	searchFor(t, f.admin, "metadatarichtext", &id)
	replyCode.Store(http.StatusOK)
	require.NoError(t, worker.Handle(ctx, app.OutboxMessage{Kind: app.SearchReindexKind}))
	index.raw(ctx, http.MethodPost, "/_refresh")
	searchFor(t, f.admin, term+"richtext", &id)
}
