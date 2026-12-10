package search

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSearchIndexPublishesOneAlias(t *testing.T) {
	target := ""
	index, seen := fakeCluster(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "HEAD /_alias/test-entities":
			if target == "" {
				w.WriteHeader(http.StatusNotFound)
			}
		case "HEAD /test-entities-v1":
		case "HEAD /test-entities-v3/_alias/test-entities":
			if target != "test-entities-v3" {
				w.WriteHeader(http.StatusNotFound)
			}
		case "GET /_alias/test-entities":
			_, _ = fmt.Fprintf(w, `{%q:{"aliases":{"test-entities":{}}}}`, target)
		case "POST /test-entities-v3/_refresh":
			_, _ = fmt.Fprint(w, `{"_shards":{"failed":0}}`)
		case "POST /_aliases":
			if target == "" {
				target = "test-entities-v1"
			} else {
				target = "test-entities-v3"
			}
			_, _ = fmt.Fprint(w, `{"acknowledged":true}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	require.NoError(t, index.EnsureReadAlias(t.Context()))
	require.Equal(t, "test-entities-v1", target)
	// Model an installed intermediate mapping as the live target at cutover.
	target = "test-entities-v2"
	require.NoError(t, index.Publish(t.Context()))
	require.Equal(t, "test-entities-v3", target)
	require.Contains(t, *seen, `POST /_aliases {"actions":[{"remove":{"alias":"test-entities","index":"test-entities-v2","must_exist":true}},{"add":{"alias":"test-entities","index":"test-entities-v3","is_write_index":true}}]}`)
}
