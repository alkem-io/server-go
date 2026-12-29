package graphql_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestSubtreeRestrictedRuntimeUsesAuthorizedConnection(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, true)
	query := `query($root:UUID!,$depth:Int!,$include:Boolean!,$first:Int!){
  subtree(root:$root,maxDepth:$depth,includeRoot:$include,first:$first){
   totalCount pageInfo{hasNextPage hasPreviousPage startCursor endCursor}
   edges{cursor node{id ... on Space{url about{displayName description}}}}
  }
 }`
	for _, tc := range []struct {
		name     string
		depth    int
		first    int
		invalid  bool
		actor    app.ActorContext
		root     uuid.UUID
		include  bool
		expected *string
		empty    bool
		unknown  bool
	}{
		{name: "public visitor", actor: app.ActorContext{Anonymous: true}, root: f.root, include: true, first: 1, expected: new("Actual persisted description")},
		{name: "private face", actor: app.ActorContext{Anonymous: true}, root: f.privateRoot, include: true, first: 1},
		{name: "private creator", actor: f.actor, root: f.privateRoot, include: true, first: 1, expected: new("Actual private description")},
		{name: "disclosed empty", actor: f.actor, root: f.root, empty: true, first: 1},
		{name: "unknown", actor: f.actor, root: uuid.New(), include: true, unknown: true, first: 1},
		{name: "negative depth", actor: f.actor, root: f.root, depth: -1, first: 1, invalid: true},
		{name: "zero first", actor: f.actor, root: f.root, invalid: true},
		{name: "first above the maximum", actor: f.actor, root: f.root, empty: true, first: 501}, // a full page, never refused (#237 A-L02)
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := f.trace.reads.Load()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				f.handler.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), tc.actor)))
			}))
			defer server.Close()
			body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"root": tc.root, "depth": tc.depth, "include": tc.include, "first": tc.first}})
			require.NoError(t, err)
			response, err := server.Client().Post(server.URL, "application/json", bytes.NewReader(body))
			require.NoError(t, err)
			defer func() { require.NoError(t, response.Body.Close()) }()
			require.Equal(t, http.StatusOK, response.StatusCode)
			var result struct {
				Errors []struct {
					Extensions struct {
						Code string `json:"code"`
					} `json:"extensions"`
				} `json:"errors"`
				Extensions struct {
					SQL int `json:"sqlQueries"`
				} `json:"extensions"`
				Data *struct {
					Subtree *struct {
						TotalCount *int `json:"totalCount"`
						Edges      []struct {
							Cursor string `json:"cursor"`
							Node   struct {
								ID    uuid.UUID `json:"id"`
								URL   *string   `json:"url"`
								About struct {
									DisplayName string  `json:"displayName"`
									Description *string `json:"description"`
								} `json:"about"`
							} `json:"node"`
						} `json:"edges"`
						PageInfo struct {
							HasNext     bool    `json:"hasNextPage"`
							HasPrevious bool    `json:"hasPreviousPage"`
							Start       *string `json:"startCursor"`
							End         *string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"subtree"`
				} `json:"data"`
			}
			require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
			if cause := f.trace.cause.Load(); cause != nil {
				t.Logf("SQLSTATE %s: %s %s", cause.Code, cause.Message, cause.Where)
			}
			if tc.invalid {
				require.Len(t, result.Errors, 1)
				require.Equal(t, "VALIDATION", result.Errors[0].Extensions.Code)
				require.Zero(t, result.Extensions.SQL)
				require.Equal(t, before, f.trace.reads.Load(), "invalid external input stops before SQL")
				return
			}
			require.Empty(t, result.Errors)
			require.Positive(t, result.Extensions.SQL)
			require.LessOrEqual(t, result.Extensions.SQL, testkit.Budget(t, query).MaxSQL)
			require.NotNil(t, result.Data)
			require.Equal(t, int64(1), f.trace.reads.Load()-before, "one bound common reader; no per-node hydration")
			require.Zero(t, f.trace.oldReads.Load())
			if tc.unknown {
				require.Nil(t, result.Data.Subtree)
				return
			}
			page := result.Data.Subtree
			require.NotNil(t, page)
			require.False(t, page.PageInfo.HasNext)
			require.False(t, page.PageInfo.HasPrevious)
			require.Nil(t, page.TotalCount, "no fabricated exact count")
			if tc.empty {
				require.Empty(t, page.Edges)
				require.Nil(t, page.PageInfo.Start)
				require.Nil(t, page.PageInfo.End)
				return
			}
			require.Len(t, page.Edges, 1)
			edge := page.Edges[0]
			require.Equal(t, tc.root, edge.Node.ID)
			require.NotNil(t, edge.Node.URL)
			require.NotEmpty(t, edge.Node.About.DisplayName)
			require.Equal(t, tc.expected, edge.Node.About.Description)
			require.NotEmpty(t, edge.Cursor)
			require.Equal(t, &edge.Cursor, page.PageInfo.Start)
			require.Equal(t, page.PageInfo.Start, page.PageInfo.End)
		})
	}
}
