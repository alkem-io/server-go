package search

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	searchadapter "github.com/alkem-io/server-go/internal/adapter/search"
	"github.com/alkem-io/server-go/internal/app"
)

const testAPIKey = "search-test-api-key"

// searchMapping is the compiled mapping as the fake stores it: a copy of the adapter's, which this package cannot read.
const searchMapping = `{"settings":{"number_of_shards":1},"mappings":{"dynamic":"strict","properties":{
 "id":{"type":"keyword"},"entity_type":{"type":"keyword"},"kind":{"type":"keyword"},"position":{"type":"keyword"},
 "depth":{"type":"byte"},"ancestors":{"type":"keyword"},"stage_id":{"type":"keyword"},"display_name":{"type":"text"},
 "tagline":{"type":"text"},"description":{"type":"text"},"location":{"type":"text"},"tags":{"type":"text"},
 "content":{"type":"text"},"why":{"type":"text"},"who":{"type":"text"},
 "message_ts":{"type":"long"},"message_revision":{"type":"keyword"}}}}`

// fakeStore serves rows from memory.
type fakeStore struct {
	mu          sync.Mutex
	rows        map[uuid.UUID]postgres.SearchEntity
	descendants map[uuid.UUID][]uuid.UUID
	fail        func(method string) error // a failing read, when a test sets one
}

func (s *fakeStore) failing(method string) error {
	if s.fail == nil {
		return nil
	}
	return s.fail(method)
}

func newFakeStore(rows ...postgres.SearchEntity) *fakeStore {
	s := &fakeStore{rows: map[uuid.UUID]postgres.SearchEntity{}, descendants: map[uuid.UUID][]uuid.UUID{}}
	for _, r := range rows {
		s.rows[r.ID] = r
	}
	return s
}

func (s *fakeStore) SearchEntities(_ context.Context, ids []uuid.UUID) ([]postgres.SearchEntity, error) {
	if err := s.failing("SearchEntities"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []postgres.SearchEntity
	for _, id := range ids {
		if r, ok := s.rows[id]; ok {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *fakeStore) SearchDescendants(_ context.Context, roots []uuid.UUID, _ []string) ([]uuid.UUID, error) {
	if err := s.failing("SearchDescendants"); err != nil {
		return nil, err
	}
	var out []uuid.UUID
	for _, id := range roots {
		for _, descendant := range s.descendants[id] {
			if !slices.Contains(roots, descendant) && !slices.Contains(out, descendant) {
				out = append(out, descendant)
			}
		}
	}
	return out, nil
}

func (s *fakeStore) SearchEntityIDsAfter(_ context.Context, _ []string, after uuid.UUID, page int32) ([]uuid.UUID, error) {
	if err := s.failing("SearchEntityIDsAfter"); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []uuid.UUID
	for id := range s.rows {
		if bytes.Compare(id[:], after[:]) > 0 {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	return ids[:min(len(ids), int(page))], nil
}

func (s *fakeStore) SearchMessages(context.Context, []uuid.UUID) ([]app.SearchMessage, error) {
	return nil, s.failing("SearchMessages")
}

func (s *fakeStore) SearchMessageIDsAfter(context.Context, uuid.UUID, int32) ([]uuid.UUID, error) {
	return nil, s.failing("SearchMessageIDsAfter")
}

// testDeclarations are the declarations as seeded: the five categories, the exclusions and the hierarchy under a space.
func testDeclarations(t *testing.T) app.SearchDeclarations {
	t.Helper()
	docs := `["excalidraw","richtext","office_text","office_sheet","office_slides","office_drawing","pdf"]`
	d, err := app.NewSearchDeclarations([][2]string{
		{"spaces", `{"type_set":[{"kinds":["space"],"position":"any","entity_type":"space"}]}`},
		{"collaboration-tools", `{"type_set":[{"kinds":["text","document","cta","gallery","poll","contributors","spaces","form"],"position":"callout","entity_type":"post"}]}`},
		{"framings", `{"type_set":[{"kinds":` + docs + `,"position":"callout","entity_type":"document"}]}`},
		{"contributions", `{"type_set":[{"kinds":["text"],"position":"response","entity_type":"post"},{"kinds":` + docs + `,"position":"response","entity_type":"document"}]}`},
		{"contributors", `{"type_set":[{"kinds":[],"position":"any","entity_type":"user"},{"kinds":[],"position":"any","entity_type":"organization"}]}`},
	}, map[string]app.SearchTypeRule{"user": {ServiceProfileExcluded: true}, "guest": {Excluded: true}},
		map[string][]string{"space": {"space", "post"}, "post": {"post", "document"}})
	require.NoError(t, err)
	return d
}

// fakeElastic is an in-memory index answering the calls search makes, recording every request.
type fakeElastic struct {
	mu       sync.Mutex
	docs     map[string]map[string]any
	requests []string // method, path and body
	fail     func(path string) int
	reject   map[string]bool // ids whose bulk item is answered 400, echoing the document
	alias    string
	indexes  map[string]bool // created indexes: a second create is refused, as Elasticsearch does
	server   *httptest.Server
}

func newFakeElastic(t *testing.T) *fakeElastic {
	f := &fakeElastic{docs: map[string]map[string]any{}, indexes: map[string]bool{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeElastic) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI()+" "+string(body))
	w.Header().Set("X-Elastic-Product", "Elasticsearch")
	if r.Header.Get("Authorization") != "APIKey "+testAPIKey {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if f.fail != nil {
		if status := f.fail(r.URL.Path); status != 0 {
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"error":{"type":"fake_failure","reason":%q},"status":%d}`, body, status)
			return
		}
	}
	if r.URL.Path == "/_aliases" {
		f.updateAlias(w, body)
		return
	}
	index, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if r.Method == http.MethodGet && index == "_alias" {
		if f.alias == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{f.alias: map[string]any{"aliases": map[string]struct{}{path: {}}}})
		return
	}
	if r.Method == http.MethodHead {
		f.head(w, index, path)
		return
	}
	f.indexRequest(w, r.Method, index, path, body)
}

func (f *fakeElastic) indexRequest(w http.ResponseWriter, method, index, path string, body []byte) {
	if !strings.HasSuffix(index, "-entities-v3") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	path = "/" + path
	if path == "/" {
		path = ""
	}
	handlers := map[string]func([]byte) string{"/_bulk": f.bulk, "/_mget": f.mget, "/_delete_by_query": f.deleteByQuery, "/_search": f.scan,
		"/_count":   func([]byte) string { return fmt.Sprintf(`{"count":%d}`, len(f.docs)) },
		"/_refresh": func([]byte) string { return `{"_shards":{"failed":0}}` }}
	switch handler := handlers[path]; {
	case method == http.MethodPut && f.indexes[index]:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"type":"resource_already_exists_exception"}}`)
	case method == http.MethodPut:
		f.indexes[index] = true
		_, _ = io.WriteString(w, `{"acknowledged":true}`)
	case method == http.MethodGet && path == "/_mapping":
		var compiled struct {
			Mappings json.RawMessage `json:"mappings"`
		}
		_ = json.Unmarshal([]byte(searchMapping), &compiled)
		stored := map[string]any{}
		for name := range f.indexes {
			stored[name] = compiled
		}
		answer, _ := json.Marshal(stored)
		_, _ = w.Write(answer)
	case handler != nil:
		_, _ = io.WriteString(w, handler(body))
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (f *fakeElastic) head(w http.ResponseWriter, index, path string) {
	present := f.indexes[index]
	if index == "_alias" || strings.HasPrefix(path, "_alias/") {
		present = f.alias != "" && (index == "_alias" || f.alias == index)
	}
	if !present {
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeElastic) updateAlias(w http.ResponseWriter, body []byte) {
	var update struct {
		Actions []map[string]struct{ Index string }
	}
	_ = json.Unmarshal(body, &update)
	for _, action := range update.Actions {
		if add, ok := action["add"]; ok {
			f.alias = add.Index
		}
	}
	_, _ = io.WriteString(w, `{"acknowledged":true}`)
}

func (f *fakeElastic) bulk(body []byte) string {
	var items []string
	lines := bufio.NewScanner(bytes.NewReader(body))
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var op map[string]struct {
			ID string `json:"_id"`
		}
		_ = json.Unmarshal(lines.Bytes(), &op)
		if a, ok := op["delete"]; ok {
			delete(f.docs, a.ID)
			items = append(items, `{"delete":{"status":200}}`)
			continue
		}
		lines.Scan()
		if f.reject[op["index"].ID] {
			echo, _ := json.Marshal(lines.Text())
			items = append(items, `{"index":{"status":400,"error":{"type":"mapper_parsing_exception","reason":`+string(echo)+`}}}`)
			continue
		}
		var doc map[string]any
		_ = json.Unmarshal(lines.Bytes(), &doc)
		f.docs[op["index"].ID] = doc
		items = append(items, `{"index":{"status":201}}`)
	}
	return `{"items":[` + strings.Join(items, ",") + `]}`
}

func (f *fakeElastic) mget(body []byte) string {
	var ask struct{ IDs []string }
	_ = json.Unmarshal(body, &ask)
	docs := make([]string, 0, len(ask.IDs))
	for _, id := range ask.IDs {
		raw, _ := json.Marshal(f.docs[id])
		docs = append(docs, `{"_id":"`+id+`","found":`+boolText(f.docs[id] != nil)+`,"_source":`+string(raw)+`}`)
	}
	return `{"docs":[` + strings.Join(docs, ",") + `]}`
}

func (f *fakeElastic) deleteByQuery(body []byte) string {
	var ask struct {
		Query struct {
			Term struct{ Ancestors string } `json:"term"`
		} `json:"query"`
	}
	_ = json.Unmarshal(body, &ask)
	for id, doc := range f.docs {
		if ancestors, _ := doc["ancestors"].([]any); slices.Contains(ancestors, any(ask.Query.Term.Ancestors)) {
			delete(f.docs, id)
		}
	}
	return `{"deleted":1}`
}

func (f *fakeElastic) scan(body []byte) string {
	var ask struct {
		Size        int      `json:"size"`
		SearchAfter []string `json:"search_after"`
	}
	_ = json.Unmarshal(body, &ask)
	var ids []string
	for id := range f.docs {
		if len(ask.SearchAfter) == 0 || id > ask.SearchAfter[0] {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	hits := make([]string, 0, ask.Size)
	for _, id := range ids[:min(len(ids), ask.Size)] {
		hits = append(hits, `{"_id":"`+id+`"}`)
	}
	return `{"hits":{"hits":[` + strings.Join(hits, ",") + `]}}`
}

func (f *fakeElastic) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *fakeElastic) ids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]string, 0, len(f.docs))
	for id := range f.docs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// newTestService is a Service over a fake store and an Elasticsearch at url, its declarations loaded.
func newTestService(t *testing.T, store store, url string) *Service {
	t.Helper()
	index, err := searchadapter.New(searchadapter.Config{URL: url, APIKey: testAPIKey, Prefix: "test"})
	require.NoError(t, err)
	return New(Deps{Index: index, Store: store, Declarations: testDeclarations(t), QueueBackfill: func(context.Context) error { return nil }})
}

// node builds a row as the store returns it; ancestors are given nearest first as (id, type) pairs.
func node(id uuid.UUID, kind, name string, ancestors ...postgres.SearchAncestor) postgres.SearchEntity {
	row := postgres.SearchEntity{ID: id, Type: kind, DisplayName: &name, Ancestors: ancestors}
	switch kind {
	case "post":
		row.ContentKind = "text"
	case "document":
		row.DocType, row.DocRole = "excalidraw", "content"
	}
	return row
}

func up(id uuid.UUID, kind string) postgres.SearchAncestor {
	return postgres.SearchAncestor{ID: id, Type: kind}
}
