package app_test

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// windowIndex ranks its candidates newest first and answers SearchRankLimit of them after the cursor, as the index
// adapter does with search_after.
type windowIndex struct {
	ranked []app.MessageSearchHit
	reads  int
}

func (*windowIndex) ServesCurrent(context.Context) (bool, error) { return true, nil }

func (i *windowIndex) RankMessages(_ context.Context, req app.MessageSearchQuery, _ []uuid.UUID) ([]app.MessageSearchHit, error) {
	i.reads++
	from := 0
	if req.CursorID != uuid.Nil {
		from = slices.IndexFunc(i.ranked, func(hit app.MessageSearchHit) bool { return hit.ID == req.CursorID }) + 1
	}
	return i.ranked[from:min(len(i.ranked), from+app.SearchRankLimit)], nil
}

// liveRepo stores only the live candidates; every other ranked candidate is stale.
type liveRepo struct {
	room          uuid.UUID
	live          map[uuid.UUID]app.SearchMessage
	before, after int // the context sizes the last read asked for
}

func (*liveRepo) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return read(ctx)
}

func (r *liveRepo) ProjectedNodes(context.Context, app.ProjectionQuery) ([]app.ProjectedNode, error) {
	return []app.ProjectedNode{{ID: r.room, Readable: true, Joined: true}}, nil
}

func (r *liveRepo) SearchMessages(_ context.Context, ids []uuid.UUID) ([]app.SearchMessage, error) {
	var rows []app.SearchMessage
	for _, id := range ids {
		if row, live := r.live[id]; live {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func (r *liveRepo) SearchMessageContexts(_ context.Context, hits []app.SearchMessage, before, after int) (map[uuid.UUID]app.RoomContextPage, error) {
	r.before, r.after = before, after
	contexts := map[uuid.UUID]app.RoomContextPage{}
	for _, hit := range hits {
		contexts[hit.ID] = app.RoomContextPage{}
	}
	return contexts, nil
}

// rankedSearch ranks total candidates in one room, of which only those at the live positions are still stored.
func rankedSearch(total int, live ...int) (*windowIndex, app.MessageSearch) {
	room := uuid.New()
	index, repo := &windowIndex{}, &liveRepo{room: room, live: map[uuid.UUID]app.SearchMessage{}}
	for i := range total {
		message := app.SearchMessage{ID: uuid.New(), RoomID: room, OriginServerTS: int64(total - i)}
		message.RevisionID = message.ID
		index.ranked = append(index.ranked, app.MessageSearchHit{SearchMessage: message})
		if slices.Contains(live, i) {
			repo.live[message.ID] = message
		}
	}
	return index, app.MessageSearch{Index: index, Repo: repo}
}

func hitIDs(hits []app.MessageSearchHit) []uuid.UUID {
	ids := make([]uuid.UUID, len(hits))
	for i, hit := range hits {
		ids[i] = hit.ID
	}
	return ids
}

// A full window says only that more candidates may follow, not that a live one does: the search reads on until a short
// window ends the candidates, so a page whose later candidates are all stale has no next page (no next_batch).
func TestMessageSearchFullWindowOfStaleTailHasNoNextPage(t *testing.T) {
	for _, total := range []int{app.SearchRankLimit, app.SearchRankLimit + 500, 2 * app.SearchRankLimit} {
		index, search := rankedSearch(total, 0)
		page, err := search.Search(context.Background(), app.MessageSearchQuery{Term: "x", Limit: 10})
		require.NoError(t, err)
		require.Equal(t, hitIDs(index.ranked[:1]), hitIDs(page.Hits), "total %d", total)
		require.False(t, page.More, "total %d: only stale candidates follow the one live hit", total)
		require.Equal(t, 1, page.Count, "total %d", total)
		require.Equal(t, total/app.SearchRankLimit+1, index.reads, "total %d: windows read up to the short one that ends the list", total)
	}
}

// The converse: a live hit in a later window fills the page or, past a full page, proves the next one.
func TestMessageSearchLiveHitInALaterWindowFillsThePageOrProvesTheNext(t *testing.T) {
	later := app.SearchRankLimit + 200
	index, search := rankedSearch(app.SearchRankLimit+500, 0, later)
	page, err := search.Search(context.Background(), app.MessageSearchQuery{Term: "x", Limit: 10})
	require.NoError(t, err)
	require.Equal(t, hitIDs([]app.MessageSearchHit{index.ranked[0], index.ranked[later]}), hitIDs(page.Hits), "the page fills across windows")
	require.False(t, page.More)

	index, search = rankedSearch(app.SearchRankLimit+500, 0, later)
	page, err = search.Search(context.Background(), app.MessageSearchQuery{Term: "x", Limit: 1})
	require.NoError(t, err)
	require.Equal(t, hitIDs(index.ranked[:1]), hitIDs(page.Hits))
	require.True(t, page.More, "a live hit beyond the full page proves a next page")
	require.Equal(t, 2, index.reads, "the next window is read before answering")

	// The next page starts after the last served hit, as the next_batch cursor does.
	served := page.Hits[len(page.Hits)-1]
	page, err = search.Search(context.Background(), app.MessageSearchQuery{Term: "x", Limit: 1, CursorTS: served.OriginServerTS, CursorID: served.ID})
	require.NoError(t, err)
	require.Equal(t, hitIDs(index.ranked[later:later+1]), hitIDs(page.Hits))
	require.False(t, page.More)
}

// The events around a hit follow the /context page rule: each side is served at most 500, whatever the client asks.
func TestMessageSearchContextIsServedAtMostFiveHundredPerSide(t *testing.T) {
	index, search := rankedSearch(1, 0)
	repo := search.Repo.(*liveRepo)
	for _, tc := range []struct{ asked, served int }{{5, 5}, {500, 500}, {501, 500}, {1 << 40, 500}} {
		page, err := search.Search(context.Background(), app.MessageSearchQuery{Term: "x", Limit: 10, WithContext: true, Before: tc.asked, After: tc.asked})
		require.NoError(t, err)
		require.Equal(t, hitIDs(index.ranked), hitIDs(page.Hits))
		require.Equal(t, [2]int{tc.served, tc.served}, [2]int{repo.before, repo.after}, "asked %d", tc.asked)
	}
}
