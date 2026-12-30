package graphql_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// assertServedCursors is the one test of the paging rule every round-based list follows (alkem-io/server-go#237,
// app.CollectPage): the public cursor is the last row actually served, scan progress stays internal. expected is the
// list the viewer may see, in order, read straight from the tables; the fixture must hide rows the viewer may not see
// in the middle of it (gaps) and at its end (a tail of rejected rows). For each page size the walk must serve every
// expected row once and in order, end with hasNextPage false and give no cursor on an empty page, and a page that is
// reported to have a next page must be followed by at least one more served row, so a rejected tail never makes a
// phantom next page.
func assertServedCursors(t *testing.T, expected []uuid.UUID, sizes []int, ask func(first int, after *string) chunkPage) {
	t.Helper()
	require.NotEmpty(t, expected)
	for _, size := range sizes {
		var walked []uuid.UUID
		pages := 0
		for after := (*string)(nil); ; pages++ {
			require.LessOrEqual(t, pages, len(expected)+1, "paging by %d ends", size)
			page := ask(size, after)
			ids := page.ids()
			if len(ids) == 0 {
				require.False(t, page.PageInfo.HasNextPage, "an empty page has no next page (size %d)", size)
				break
			}
			require.LessOrEqual(t, len(ids), size)
			require.NotNil(t, page.PageInfo.EndCursor, "a page with rows has the cursor of its last row (size %d)", size)
			walked = append(walked, ids...)
			if !page.PageInfo.HasNextPage {
				break
			}
			require.Less(t, len(walked), len(expected), "hasNextPage after the last visible row is a phantom next page (size %d)", size)
			after = page.PageInfo.EndCursor
		}
		require.Equal(t, expected, walked, "paging by %d serves every visible row once, in order", size)
	}
}
