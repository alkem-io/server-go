package search

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
)

func TestSearchEnsureChecksAnExistingMapping(t *testing.T) {
	stored := mapping
	index, seen := fakeCluster(t, "", func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPut {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":{"type":"resource_already_exists_exception"}}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"test-entities-v3":%s}`, stored)
	})
	require.NoError(t, index.Ensure(t.Context()))
	require.Equal(t, "GET /test-entities-v3/_mapping ", (*seen)[1])
	stored = strings.Replace(mapping, `"depth":{"type":"byte"},`, "", 1)
	require.EqualError(t, index.Ensure(t.Context()), "the search index holds another mapping")
	refused, _ := fakeCluster(t, "", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `{"error":{"type":"security_exception"}}`)
	})
	require.EqualError(t, refused.Ensure(t.Context()), "elasticsearch answered 403 security_exception")
	_, err := refused.IDsAfter(t.Context(), nil, 10)
	require.EqualError(t, err, "elasticsearch answered 403 security_exception")
	unreadable, _ := fakeCluster(t, "", func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(map[string]int{http.MethodPut: http.StatusBadRequest, http.MethodGet: http.StatusForbidden}[req.Method])
		_, _ = fmt.Fprint(w, `{"error":{"type":"resource_already_exists_exception"}}`)
	})
	require.EqualError(t, unreadable.Ensure(t.Context()), "elasticsearch answered 403 resource_already_exists_exception", "the stored mapping must be readable")
	_, err = New(Config{URL: "http://[::1", Prefix: "test"})
	require.EqualError(t, err, "elasticsearch client could not be built", "an error names no address")
}

func TestSearchBulkOutcomes(t *testing.T) {
	answer := func(items int, item func(i int) string) string {
		out := make([]string, items)
		for i := range out {
			out[i] = item(i)
		}
		return `{"errors":true,"items":[` + strings.Join(out, ",") + `]}`
	}
	actions := make([]Action, 1200)
	for i := range actions {
		actions[i] = Action{ID: uuid.New(), Document: &Document{ID: uuid.New(), EntityType: "post", Kind: "text"}}
	}
	actions[3].Document = nil
	index, seen := fakeCluster(t, "", func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		items := strings.Count(string(body), `{"index":{"_id"`) + strings.Count(string(body), `{"delete":{"_id"`)
		_, _ = fmt.Fprint(w, answer(items, func(i int) string {
			switch i {
			case 3:
				return `{"delete":{"status":404}}`
			case 7:
				return `{"index":{"status":400,"error":{"type":"strict_dynamic_mapping_exception"}}}`
			}
			return `{"index":{"status":201}}`
		}))
	})
	rejected, err := index.Bulk(t.Context(), actions)
	require.NoError(t, err)
	require.Len(t, *seen, 3, "1,200 actions are three requests")
	require.Contains(t, (*seen)[0], "/test-entities-v3/_bulk?filter_path=errors,items.*.status,items.*.error.type")
	require.Equal(t, map[uuid.UUID]string{actions[7].ID: "400 strict_dynamic_mapping_exception", actions[507].ID: "400 strict_dynamic_mapping_exception",
		actions[1007].ID: "400 strict_dynamic_mapping_exception"}, rejected, "a deleted id that was absent is deleted; another refusal is rejected")
	throttled, _ := fakeCluster(t, "", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"errors":true,"items":[{"index":{"status":201}},{"index":{"status":429,"error":{"type":"es_rejected_execution_exception"}}}]}`)
	})
	_, err = throttled.Bulk(t.Context(), actions[:2])
	require.EqualError(t, err, "elasticsearch answered 429 es_rejected_execution_exception", "a 429 item fails the whole batch")
	_, err = throttled.Bulk(t.Context(), actions[:3])
	require.EqualError(t, err, "elasticsearch answered 2 of 3 items")
}

// TestSearchIndexAgainstTheDisposableCluster runs the writes and the reads against the test environment's own cluster,
// under an index of this test alone.
func TestSearchBulkBoundsRequestBytes(t *testing.T) {
	actions := make([]Action, 5)
	for i := range actions {
		actions[i] = Action{ID: uuid.New(), Document: &Document{ID: uuid.New(), Content: strings.Repeat("a", 6<<20)}}
	}
	var sizes []int
	index, _ := fakeCluster(t, "", func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		sizes = append(sizes, len(body))
		items := strings.Count(string(body), `{"index":{"_id"`)
		_, _ = fmt.Fprint(w, `{"items":[`+strings.TrimSuffix(strings.Repeat(`{"index":{"status":201}},`, items), ",")+`]}`)
	})
	rejected, err := index.Bulk(t.Context(), actions)
	require.NoError(t, err)
	require.Empty(t, rejected)
	require.Len(t, sizes, 2, "a request is sent once it holds bulkBytes")
	require.Less(t, sizes[0], bulkBytes+7<<20)
}

func TestSearchIndexAgainstTheDisposableCluster(t *testing.T) {
	endpoint := config.IntegrationElasticsearchURL()
	require.NotEmpty(t, endpoint, "ELASTICSEARCH_URL required")
	index, err := New(Config{URL: endpoint, Prefix: "search-test-" + strings.ReplaceAll(uuid.NewString(), "-", "")})
	require.NoError(t, err)
	ctx := t.Context()
	require.NoError(t, index.Ensure(ctx))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		require.NoError(t, index.do(ctx, http.MethodDelete, "", nil, nil))
	})
	require.NoError(t, index.Ensure(ctx), "an existing index with the compiled mapping is accepted")
	require.NoError(t, index.do(ctx, http.MethodPut, "/_settings", []byte(`{"index":{"refresh_interval":"-1"}}`), nil))
	space, callout, response, gone := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	zero, stage := 0, uuid.New()
	docs := []Action{
		{ID: space, Document: &Document{ID: space, EntityType: "space", Kind: "space", Depth: &zero, DisplayName: "Harbour " + marker, Tags: []string{"sea"}}},
		{ID: callout, Document: &Document{ID: callout, EntityType: "post", Kind: "text", Position: "callout", Ancestors: []uuid.UUID{space},
			StageID: &stage, DisplayName: "Callout", Tagline: "t", Description: "d", Location: "Delft NL"}},
		{ID: response, Document: &Document{ID: response, EntityType: "post", Kind: "text", Position: "response", Ancestors: []uuid.UUID{callout, space}}},
		{ID: gone},
	}
	rejected, err := index.Bulk(ctx, docs)
	require.NoError(t, err)
	require.Empty(t, rejected, "every field of the document is a field of the mapping")
	require.NoError(t, index.do(ctx, http.MethodPost, "/_refresh", nil, nil))
	count, err := index.Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, count)
	keys, err := index.Stored(ctx, []uuid.UUID{callout, gone})
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID]StoredKeys{callout: {Ancestors: []uuid.UUID{space}, StageID: &stage}}, keys)
	first, err := index.IDsAfter(ctx, nil, 2)
	require.NoError(t, err)
	rest, err := index.IDsAfter(ctx, &first[1], 2)
	require.NoError(t, err)
	require.ElementsMatch(t, []uuid.UUID{space, callout, response}, append(first, rest...), "the scan pages to its end")
	late := uuid.New()
	rejected, err = index.Bulk(ctx, []Action{{ID: late, Document: &Document{
		ID: late, EntityType: "post", Kind: "text", Position: "response", Ancestors: []uuid.UUID{callout, space},
	}}})
	require.NoError(t, err)
	require.Empty(t, rejected)
	count, err = index.Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, count, "the latest successful write has not refreshed")
	require.NoError(t, index.DeleteByAncestor(ctx, callout))
	require.NoError(t, index.do(ctx, http.MethodPost, "/_refresh", nil, nil))
	count, err = index.Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	var strict struct{ Errors bool }
	line, _ := json.Marshal(map[string]any{"id": space, "unknown": true})
	require.NoError(t, index.do(ctx, http.MethodPost, "/_bulk", []byte(`{"index":{"_id":"`+space.String()+`"}}`+"\n"+string(line)+"\n"), &strict))
	require.True(t, strict.Errors, "the mapping refuses an unknown field")
}

func TestSearchDeleteByAncestorReportsPartialFailure(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"timed_out":false,"failures":[]}`, ""},
		{`{"timed_out":true,"failures":[]}`, "timed out=true"},
		{`{"timed_out":false,"failures":[{"cause":{"reason":"sensitive raw data"}}]}`, "failures=1"},
		{`{"timed_out":false,"failures":[],"version_conflicts":1}`, "version conflicts=1"},
		{"", "pre-delete refresh incomplete"},
	} {
		index, _ := fakeCluster(t, "", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/_refresh") {
				if tc.body == "" {
					_, _ = io.WriteString(w, `{"_shards":{"failed":1,"failures":[{"reason":"sensitive raw data"}]}}`)
					return
				}
				_, _ = io.WriteString(w, `{"_shards":{"failed":0}}`)
				return
			}
			if tc.body == "" {
				t.Error("delete ran after a partial refresh")
			}
			_, _ = io.WriteString(w, tc.body)
		})
		err := index.DeleteByAncestor(t.Context(), uuid.New())
		if tc.want == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "sensitive raw data")
		}
	}
}

func TestSearchReconcileRefusesPartialReads(t *testing.T) {
	for _, tc := range []struct{ path, body, want string }{
		{"/_mget", `{"docs":[{"error":{"reason":"sensitive raw data"}}]}`, "scope key lookup failed"},
		{"/_search", `{"timed_out":true,"hits":{"hits":[]}}`, "timed out=true"},
		{"/_search", `{"_shards":{"failed":1,"failures":[{"reason":"sensitive raw data"}]}}`, "failed shards=1"},
	} {
		index, _ := fakeCluster(t, "", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, tc.body)
		})
		var err error
		if tc.path == "/_mget" {
			_, err = index.Stored(t.Context(), []uuid.UUID{uuid.New()})
		} else {
			_, err = index.IDsAfter(t.Context(), nil, 1)
		}
		require.ErrorContains(t, err, tc.want)
		require.NotContains(t, err.Error(), "sensitive raw data")
	}
}
