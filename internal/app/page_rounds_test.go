package app_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// rejectingSource is a candidate list where the rows in rejected are not visible: a round reads span candidates after
// its own scan position and returns the visible ones.
type rejectingSource struct {
	candidates int
	rejected   map[int]bool
	position   int
	rounds     []int
}

func (s *rejectingSource) round(_ context.Context, span int) (app.RoundRead[int], error) {
	s.rounds = append(s.rounds, span)
	out := app.RoundRead[int]{}
	for out.Read < span && s.position < s.candidates {
		row := s.position
		s.position++
		out.Read++
		if !s.rejected[row] {
			out.Rows = append(out.Rows, row)
		}
	}
	out.Done = s.position >= s.candidates
	return out, nil
}

// A page is the first rows the caller may see, the next page starts after the last row served, a gap of rejected rows
// never ends a page early and a tail of rejected rows never gives a next page.
func TestCollectPageServesVisibleRowsAndNeverAnchorsAtRejectedOnes(t *testing.T) {
	const total = 40
	rejected := map[int]bool{}
	for _, row := range []int{3, 4, 5, 6, 7, 20, 21, 36, 37, 38, 39} { // a gap, another gap and a tail of rejected rows
		rejected[row] = true
	}
	var visible []int
	for row := range total {
		if !rejected[row] {
			visible = append(visible, row)
		}
	}
	for _, first := range []int{1, 2, 3, 7, 50} {
		var served []int
		after := -1 // the public cursor: the last row served
		for pages := 0; ; pages++ {
			require.Less(t, pages, total+2, "paging by %d never ends", first)
			source := &rejectingSource{candidates: total, rejected: rejected, position: after + 1}
			page, hasNext, err := app.CollectPage(t.Context(), first, source.round)
			require.NoError(t, err)
			require.LessOrEqual(t, len(page), first)
			if len(page) == 0 {
				require.False(t, hasNext, "an empty page has no next page")
				break
			}
			for _, row := range page {
				require.False(t, rejected[row], "a rejected row is never served")
			}
			served = append(served, page...)
			after = page[len(page)-1]
			if !hasNext {
				break
			}
		}
		require.Equal(t, visible, served, "paging by %d reaches every visible row once", first)
	}
	// the last page before a tail of rejected rows has no next page and no cursor beyond its own last row
	source := &rejectingSource{candidates: total, rejected: rejected, position: 35}
	page, hasNext, err := app.CollectPage(t.Context(), 1, source.round)
	require.NoError(t, err)
	require.Equal(t, []int{35}, page)
	require.False(t, hasNext, "rows 36 to 39 are rejected: no next page")
}

// A request for 50 reads about 50 candidates: the spans are first+1 and then twice the last.
func TestCollectPageReadsOnlyTheSpansThePageNeeds(t *testing.T) {
	source := &rejectingSource{candidates: 1000, rejected: map[int]bool{}}
	page, hasNext, err := app.CollectPage(t.Context(), 50, source.round)
	require.NoError(t, err)
	require.Len(t, page, 50)
	require.True(t, hasNext)
	require.Equal(t, []int{51}, source.rounds)
	hidden := map[int]bool{}
	for row := range 1000 {
		hidden[row] = row%3 != 0
	}
	source = &rejectingSource{candidates: 1000, rejected: hidden}
	page, hasNext, err = app.CollectPage(t.Context(), 50, source.round)
	require.NoError(t, err)
	require.Len(t, page, 50)
	require.True(t, hasNext)
	require.Equal(t, []int{51, 102}, source.rounds)
	_, _, err = app.CollectPage(t.Context(), 0, source.round)
	require.NoError(t, err)
}
