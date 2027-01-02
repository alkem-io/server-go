package app_test

import (
	"context"
	"strconv"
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

// Lists read together cost one round per span for all the keys still reading: a key that fills its page in the first
// round stops there, the other reads on alone, and a key whose visible rows are followed only by rejected ones gets no
// next page.
func TestCollectPagesReadsTheKeysStillReadingInOneRound(t *testing.T) {
	sources := map[string]*rejectingSource{
		"full":   {candidates: 10, rejected: map[int]bool{}},
		"sparse": {candidates: 9, rejected: map[int]bool{0: true, 1: true, 2: true, 5: true, 6: true, 7: true, 8: true}},
	}
	var calls [][]string
	pages, err := app.CollectPages(t.Context(), 2, []string{"full", "sparse"}, func(ctx context.Context, span int, reading []string) (map[string]app.RoundRead[int], error) {
		calls = append(calls, append([]string(nil), reading...))
		reads := make(map[string]app.RoundRead[int], len(reading))
		for _, key := range reading {
			read, err := sources[key].round(ctx, span)
			if err != nil {
				return nil, err
			}
			reads[key] = read
		}
		return reads, nil
	})
	require.NoError(t, err)
	require.Equal(t, [][]string{{"full", "sparse"}, {"sparse"}}, calls)
	require.Equal(t, []int{3}, sources["full"].rounds)
	require.Equal(t, []int{3, 6}, sources["sparse"].rounds)
	require.Equal(t, app.PageResult[int]{Page: []int{0, 1}, HasNext: true}, pages["full"])
	require.Equal(t, app.PageResult[int]{Page: []int{3, 4}}, pages["sparse"], "rows 5 to 8 are rejected: no next page")
}

// SpanRead counts every row of the round as read, moves the position past each, keeps the visible ones and never sets
// Done.
func TestSpanReadKeepsVisibleRowsAndMovesPastEveryRow(t *testing.T) {
	var moved []int
	read := app.SpanRead([]int{1, 2, 3, 4},
		func(n int) bool { return n%2 == 1 }, strconv.Itoa, func(n int) { moved = append(moved, n) })
	require.Equal(t, app.RoundRead[string]{Rows: []string{"1", "3"}, Read: 4}, read)
	require.Equal(t, []int{1, 2, 3, 4}, moved)
}
