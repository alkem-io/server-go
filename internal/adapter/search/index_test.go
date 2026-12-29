package search

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/elastic/elastic-transport-go/v8/elastictransport"
	"github.com/elastic/go-elasticsearch/v9"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

const marker = "zq-search-marker-7c1"

// fakeCluster answers as Elasticsearch through run, recording each request's path and body.
func fakeCluster(t *testing.T, key string, run http.HandlerFunc) (*Index, *[]string) {
	t.Helper()
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		seen = append(seen, req.Method+" "+req.URL.RequestURI()+" "+string(body))
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		run(w, req)
	}))
	t.Cleanup(server.Close)
	index, err := New(Config{URL: server.URL, APIKey: key, Prefix: "test"})
	require.NoError(t, err)
	return index, &seen
}

func TestSearchIndexSendsTheKeyOnlyWhenSet(t *testing.T) {
	for _, key := range []string{"", "a2V5"} {
		index, _ := fakeCluster(t, key, func(w http.ResponseWriter, req *http.Request) {
			if key == "" {
				assert.Empty(t, req.Header.Get("Authorization"))
			} else {
				assert.Equal(t, "APIKey "+key, req.Header.Get("Authorization"))
			}
			_, _ = fmt.Fprint(w, `{"count":3}`)
		})
		count, err := index.Count(t.Context())
		require.NoError(t, err)
		require.Equal(t, 3, count)
	}
}

func TestSearchIndexTrustsItsCAOnly(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		_, _ = fmt.Fprint(w, `{"count":1}`)
	}))
	t.Cleanup(server.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	trusted, err := New(Config{URL: server.URL, Prefix: "test", CACert: ca})
	require.NoError(t, err)
	_, err = trusted.Count(t.Context())
	require.NoError(t, err)
	untrusted, err := New(Config{URL: server.URL, Prefix: "test"})
	require.NoError(t, err)
	_, err = untrusted.Count(t.Context())
	require.Error(t, err)
	require.NotContains(t, err.Error(), strings.TrimPrefix(server.URL, "https://"), "a transport failure names its type only")
}

func TestSearchIndexErrorsCarryStatusAndTypeOnly(t *testing.T) {
	index, seen := fakeCluster(t, "", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":{"type":"query_shard_exception","reason":"failed to parse [%s]"}}`, marker)
	})
	_, err := index.Rank(t.Context(), app.SearchCriteria{Terms: []string{marker}})
	require.EqualError(t, err, "elasticsearch answered 400 query_shard_exception")
	require.Contains(t, (*seen)[0], "POST /test-entities/_search ", "reads use the alias without ignore_unavailable")
	missing, _ := fakeCluster(t, "", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `{"error":{"type":"index_not_found_exception"}}`)
	})
	_, err = missing.Match(t.Context(), app.SearchCriteria{Terms: []string{"x"}}, []uuid.UUID{uuid.New()})
	require.EqualError(t, err, "elasticsearch answered 404 index_not_found_exception", "a missing index is an error, not an empty answer")
	require.Equal(t, "elasticsearch answered 404 index_not_found_exception", logging.ErrorDetails(err).Interface.(error).Error(),
		"a known type is logged in authored wording")
	echoing, _ := fakeCluster(t, "", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprintf(w, `{"error":{"type":"%s"}}`, marker)
	})
	_, err = echoing.Count(t.Context())
	var refused StatusError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, StatusError{http.StatusForbidden, marker}, refused, "the typed error keeps the answer")
	require.Equal(t, "elasticsearch answered 403", logging.ErrorDetails(err).Interface.(error).Error(),
		"an unknown type from the body is not logged")
	broken, _ := fakeCluster(t, "", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, marker) })
	_, err = broken.Count(t.Context())
	require.EqualError(t, err, "elasticsearch answer not understood")
}

func TestSearchQueryBodies(t *testing.T) {
	scope, stage := uuid.MustParse("00000000-0000-0000-0000-0000000000aa"), uuid.MustParse("00000000-0000-0000-0000-0000000000bb")
	index, seen := fakeCluster(t, "", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"hits":{"hits":[{"_id":"00000000-0000-0000-0000-0000000000cc","_score":2.5,"highlight":{"tags":["\u0001Marker\u0002 \u0001marker\u0002"]}}]}}`)
	})
	spaces := []app.SearchTuple{{EntityType: "space", Kinds: []string{"space"}, Position: "any"}}
	content := []app.SearchTuple{{EntityType: "post", Kinds: []string{"text"}, Position: "response"}, {EntityType: "document", Position: "response"}}
	ranks, err := index.Rank(t.Context(), app.SearchCriteria{Terms: []string{marker, "two"}, Types: []string{"SPACE"}, Tuples: spaces})
	require.NoError(t, err)
	require.Equal(t, []app.SearchRank{{ID: uuid.MustParse("00000000-0000-0000-0000-0000000000cc"), Score: 2.5}}, ranks)
	_, err = index.Rank(t.Context(), app.SearchCriteria{Terms: []string{"t"}, Scope: &scope, Stage: &stage, Tuples: content})
	require.NoError(t, err)
	_, err = index.Rank(t.Context(), app.SearchCriteria{Terms: []string{"t"}, Types: []string{"SUBSPACE"}, Tuples: spaces})
	require.NoError(t, err)
	matched, err := index.Match(t.Context(), app.SearchCriteria{Terms: []string{"t"}}, []uuid.UUID{scope})
	require.NoError(t, err)
	require.Equal(t, []string{"marker"}, matched[uuid.MustParse("00000000-0000-0000-0000-0000000000cc")])
	golden := []string{
		`{"_source":false,"query":{"bool":{"filter":[{"bool":{"minimum_should_match":1,"should":[{"bool":{"filter":[{"term":{"entity_type":"space"}},{"terms":{"kind":["space"]}}]}}]}},{"term":{"depth":0}}],"must":{"multi_match":{"fields":["display_name^3","tags^2","tagline","description","location","content","why","who"],"query":"` + marker + ` two","type":"most_fields"}}}},"size":1000,"sort":[{"_score":"desc"},{"id":"desc"}],"track_total_hits":false}`,
		`{"_source":false,"query":{"bool":{"filter":[{"bool":{"minimum_should_match":1,"should":[{"bool":{"filter":[{"term":{"entity_type":"post"}},{"terms":{"kind":["text"]}},{"term":{"position":"response"}}]}},{"bool":{"filter":[{"term":{"entity_type":"document"}},{"term":{"position":"response"}}]}}]}},{"term":{"ancestors":"00000000-0000-0000-0000-0000000000aa"}},{"term":{"stage_id":"00000000-0000-0000-0000-0000000000bb"}}],"must":{"multi_match":{"fields":["display_name^3","tags^2","tagline","description","location","content","why","who"],"query":"t","type":"most_fields"}}}},"size":1000,"sort":[{"_score":"desc"},{"id":"desc"}],"track_total_hits":false}`,
		`{"_source":false,"query":{"bool":{"filter":[{"bool":{"minimum_should_match":1,"should":[{"bool":{"filter":[{"term":{"entity_type":"space"}},{"terms":{"kind":["space"]}}]}}]}},{"range":{"depth":{"gte":1}}}],"must":{"multi_match":{"fields":["display_name^3","tags^2","tagline","description","location","content","why","who"],"query":"t","type":"most_fields"}}}},"size":1000,"sort":[{"_score":"desc"},{"id":"desc"}],"track_total_hits":false}`,
	}
	for i, want := range golden {
		_, body, _ := strings.Cut((*seen)[i], "_search ")
		require.JSONEq(t, want, body)
		require.NotContains(t, body, "query_string")
	}
	_, highlight, _ := strings.Cut((*seen)[3], "_search ")
	var asked struct {
		Highlight struct{ Fields map[string]any }
		Query     struct {
			Bool struct{ Filter []map[string]any }
		}
	}
	require.NoError(t, json.Unmarshal([]byte(highlight), &asked))
	require.Len(t, asked.Highlight.Fields, 8)
	require.Equal(t, []map[string]any{{"ids": map[string]any{"values": []any{scope.String()}}}}, asked.Query.Bool.Filter)
}

// A bulk write takes as long as the cluster needs: an answer after twelve seconds completes the write.
func TestSearchIndexWaitsForASlowBulk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(12 * time.Second):
			}
			header := http.Header{"X-Elastic-Product": {"Elasticsearch"}, "Content-Type": {"application/json"}}
			return &http.Response{StatusCode: http.StatusOK, Header: header, Request: r,
				Body: io.NopCloser(strings.NewReader(`{"errors":false,"items":[{"index":{"status":201}}]}`))}, nil
		})
		client, err := elasticsearch.New(elasticsearch.WithAddresses("http://elasticsearch.test"),
			elasticsearch.WithTransportOptions(elastictransport.WithDisableRetry(), elastictransport.WithTransport(slow)))
		require.NoError(t, err)
		index := &Index{client: client, name: "test-entities-v" + mappingVersion}
		rejected, err := index.Bulk(t.Context(), []Action{{ID: uuid.New(), Document: &Document{}}})
		require.NoError(t, err, "a bulk answered after twelve seconds is written")
		require.Empty(t, rejected)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
