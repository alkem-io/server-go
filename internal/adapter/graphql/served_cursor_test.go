package graphql_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type chunkEdge struct {
	Cursor string
	Node   struct{ ID uuid.UUID }
}

type chunkPage struct {
	TotalCount *int
	Edges      []chunkEdge
	PageInfo   struct {
		HasNextPage bool
		EndCursor   *string
	}
}

func (p chunkPage) ids() []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(p.Edges))
	for _, edge := range p.Edges {
		ids = append(ids, edge.Node.ID)
	}
	return ids
}

// servedSizes are the page sizes the paging rule is checked at: one smaller than a round, one at the usual page, one at
// a large page.
var servedSizes = []int{7, 50, 333}

// assertServedCursors is the one test of the paging rule every round-based list follows (alkem-io/server-go#237,
// app.CollectPage): the public cursor is the last row actually served, scan progress stays internal. expected is the
// list the viewer may see, in order, read straight from the tables; the fixture must hide rows the viewer may not see
// in the middle of it (gaps) and at its end (a tail of rejected rows). The document must select `edges{cursor node{id}}`.
// For each page size the walk must serve every expected row once and in order, and every page must be full unless it
// is the last; the page's endCursor must be exactly the cursor of its last edge (so a cursor on a hidden row, which
// still passes an id-order check, fails), nil on an empty page; a page that reports a next page must be followed by at
// least one more served row, so a rejected tail never makes a phantom next page; and one more request after the last
// served row must return no edge, no cursor and no next page.
func assertServedCursors(t *testing.T, expected []uuid.UUID, sizes []int, ask func(first int, after *string) chunkPage) {
	t.Helper()
	require.NotEmpty(t, expected)
	for _, size := range sizes {
		var walked []uuid.UUID
		var end *string
		pages := 0
		for after := (*string)(nil); ; pages++ {
			require.LessOrEqual(t, pages, len(expected)+1, "paging by %d ends", size)
			page := ask(size, after)
			ids := page.ids()
			if len(ids) == 0 {
				require.False(t, page.PageInfo.HasNextPage, "an empty page has no next page (size %d)", size)
				require.Nil(t, page.PageInfo.EndCursor, "an empty page has no cursor (size %d)", size)
				break
			}
			require.LessOrEqual(t, len(ids), size)
			last := page.Edges[len(page.Edges)-1].Cursor
			require.NotEmpty(t, last, "the document selects the edge cursor (size %d)", size)
			require.NotNil(t, page.PageInfo.EndCursor, "a page with rows has the cursor of its last row (size %d)", size)
			require.Equal(t, last, *page.PageInfo.EndCursor, "the page cursor is the cursor of the last row served, never of a rejected row (size %d)", size)
			walked = append(walked, ids...)
			end = page.PageInfo.EndCursor
			if !page.PageInfo.HasNextPage {
				break
			}
			require.Len(t, ids, size, "a page that has a next page is full (size %d)", size)
			require.Less(t, len(walked), len(expected), "hasNextPage after the last visible row is a phantom next page (size %d)", size)
			after = page.PageInfo.EndCursor
		}
		require.Equal(t, expected, walked, "paging by %d serves every visible row once, in order", size)
		// one more request after the last served row: nothing is left, so the page is empty and carries no cursor
		tail := ask(size, end)
		require.Empty(t, tail.Edges, "no row follows the last served row (size %d)", size)
		require.False(t, tail.PageInfo.HasNextPage, "an empty page has no next page (size %d)", size)
		require.Nil(t, tail.PageInfo.EndCursor, "an empty page has no cursor (size %d)", size)
	}
}
