package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

func TestPostCardResponsePagesOverHTTP(t *testing.T) {
	// Serial: asserts a latency budget.
	unsetDocumentOpen(t)
	f := documentFixtureWithSQLStats(t, true)
	postControlsStage(t, f)
	parent, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Callout with responses", map[string]any{
		"response_kind": "text", "response_policy": map[string]any{"who": "members", "accept_new": true},
	}, nil))
	require.Empty(t, codes)
	for _, actor := range []uuid.UUID{f.admin, f.member} {
		_, codes = postControlsCreate(t, f, actor, parent, postControlsBlueprint("text", "Response", map[string]any{}, nil))
		require.Empty(t, codes)
	}
	other, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Second callout", map[string]any{
		"response_kind": "text", "response_policy": map[string]any{"who": "members", "accept_new": true},
	}, nil))
	require.Empty(t, codes)
	_, codes = postControlsCreate(t, f, f.member, other, postControlsBlueprint("text", "Own response", map[string]any{}, nil))
	require.Empty(t, codes)
	type responsePage struct {
		TotalCount int
		Edges      []struct{ Node struct{ ID uuid.UUID } }
		PageInfo   struct {
			HasNextPage, HasPreviousPage bool
			EndCursor                    string
		}
	}
	type card struct {
		ID       uuid.UUID
		URL      *string
		All, Own responsePage
	}
	const fragment = `fragment Page on Post{url
	  all: responses(first:1,after:$after){totalCount edges{node{id}} pageInfo{endCursor hasNextPage hasPreviousPage}}
	  own: responses(mine:true){totalCount edges{node{id}}}
	}`
	const nodeRead = `query($id:UUID!,$after:String){node(id:$id){id ...Page}}` + fragment
	const subtreeRead = `query($id:UUID!,$after:String){
	  subtree(root:$id,maxDepth:0,includeRoot:true){edges{node{id ...Page}}}
	}` + fragment
	const resolveRead = `query($url:String!,$after:String){resolve(url:$url){node{id ...Page}}}` + fragment
	const multiRead = `query($id:UUID!,$after:String){
	  subtree(root:$id,maxDepth:1,types:["post"],kinds:["text"],kindTypes:["post"]){edges{node{id ...Page}}}
	}` + fragment
	const mergedRead = `query($id:UUID!){node(id:$id){...on Post{
	  responses(first:1){totalCount}
	  responses(first:1){edges{node{id responses(first:1){totalCount}}}}
	}}}`
	var data struct {
		Node    *card
		Subtree struct{ Edges []struct{ Node card } }
		Resolve struct{ Node *card }
	}
	vars := map[string]any{"id": parent}
	require.Empty(t, f.call(t, f.member, nodeRead, vars, &data))
	require.NotNil(t, data.Node)
	require.Equal(t, 2, data.Node.All.TotalCount)
	require.Len(t, data.Node.All.Edges, 1)
	require.True(t, data.Node.All.PageInfo.HasNextPage)
	require.Equal(t, 1, data.Node.Own.TotalCount)
	require.Len(t, data.Node.Own.Edges, 1)
	require.Empty(t, f.call(t, f.member, subtreeRead, vars, &data))
	require.Len(t, data.Subtree.Edges, 1)
	require.Equal(t, *data.Node, data.Subtree.Edges[0].Node)
	var merged struct {
		Node struct {
			Responses struct {
				TotalCount int
				Edges      []struct {
					Node struct{ Responses *responsePage }
				}
			}
		}
	}
	require.Empty(t, f.call(t, f.member, mergedRead, vars, &merged))
	require.Equal(t, 2, merged.Node.Responses.TotalCount)
	require.Len(t, merged.Node.Responses.Edges, 1)
	require.NotNil(t, merged.Node.Responses.Edges[0].Node.Responses)
	require.NotNil(t, data.Node.URL)
	require.Empty(t, f.call(t, f.member, resolveRead, map[string]any{"url": *data.Node.URL}, &data))
	require.Equal(t, data.Node, data.Resolve.Node)
	require.Empty(t, f.call(t, f.outsider, nodeRead, vars, &data))
	require.Nil(t, data.Node)
	require.Empty(t, f.call(t, f.member, nodeRead, vars, &data))

	vars["after"] = data.Node.All.PageInfo.EndCursor
	first := data.Node.All.Edges[0].Node.ID
	require.Empty(t, f.call(t, f.member, nodeRead, vars, &data))
	require.Equal(t, 2, data.Node.All.TotalCount)
	require.True(t, data.Node.All.PageInfo.HasPreviousPage)
	require.False(t, data.Node.All.PageInfo.HasNextPage)
	require.Len(t, data.Node.All.Edges, 1)
	require.NotEqual(t, first, data.Node.All.Edges[0].Node.ID)

	batch := map[string]any{"id": f.space}
	require.Empty(t, f.call(t, f.member, multiRead, batch, &data))
	counts := map[uuid.UUID][2]int{}
	for _, edge := range data.Subtree.Edges {
		counts[edge.Node.ID] = [2]int{edge.Node.All.TotalCount, edge.Node.Own.TotalCount}
	}
	require.Equal(t, map[uuid.UUID][2]int{parent: {2, 1}, other: {1, 1}}, counts)
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range cap(samples) {
		start := time.Now()
		result := f.graphql(t, t.Context(), f.member, multiRead, batch)
		elapsed := time.Since(start)
		var stats struct {
			Errors     []json.RawMessage
			Extensions struct{ SQLQueries, SQLControls int }
		}
		require.NoError(t, json.Unmarshal(result.Body.Bytes(), &stats))
		require.Empty(t, stats.Errors)
		require.Equal(t, 4, stats.Extensions.SQLQueries) // actor bind, parent page, both response windows, response headers
		samples = append(samples, testkit.BudgetSample{SQLQueries: stats.Extensions.SQLQueries, SQLControls: stats.Extensions.SQLControls, Elapsed: elapsed})
	}
	testkit.AssertBudget(t, multiRead, "two post cards and both response windows on each", samples)
}
