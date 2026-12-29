package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type snapshotProjection struct{ nodes []app.ProjectedNode }

func (p snapshotProjection) ProjectedNodes(context.Context, app.ProjectionQuery) ([]app.ProjectedNode, error) {
	return p.nodes, nil
}

func (snapshotProjection) WorldReadable(context.Context, []uuid.UUID) (map[uuid.UUID]bool, error) {
	return map[uuid.UUID]bool{}, nil
}

// freshMembership is the later verdict: every room readable and joined unless overridden.
type freshMembership map[uuid.UUID]app.RoomMembership

func (f freshMembership) Memberships(_ context.Context, q app.RoomMembershipQuery) ([]app.RoomMembership, error) {
	out := make([]app.RoomMembership, 0, len(q.RoomIDs))
	for _, id := range q.RoomIDs {
		m, ok := f[id]
		if !ok {
			m = app.RoomMembership{RoomID: id, Readable: true, Joined: true, JoinedCount: 1}
		}
		out = append(out, m)
	}
	return out, nil
}

type failingMembership struct{}

func (failingMembership) Memberships(context.Context, app.RoomMembershipQuery) ([]app.RoomMembership, error) {
	return nil, errors.New("membership unavailable")
}

// The projection snapshot R → {B, D}, B → C, all readable and joined; membership is read after it and may only narrow.
func TestHierarchyFreshMembershipNarrowsRowsEdgesAndRoot(t *testing.T) {
	ctx := context.Background()
	r, b, c, d := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	at := time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)
	node := func(id uuid.UUID, typ string, parent *uuid.UUID, n int) app.ProjectedNode {
		return app.ProjectedNode{ID: id, EntityType: typ, ProjectedParentID: parent, Readable: true, Joined: true, CreatedAt: at.Add(time.Duration(n) * time.Minute)}
	}
	snapshot := snapshotProjection{[]app.ProjectedNode{node(r, "space", nil, 0), node(b, "space", &r, 1), node(d, "space", &r, 2), node(c, "room", &b, 3)}}
	hierarchy := func(fresh freshMembership, q app.HierarchyQuery) (*app.HierarchyPage, error) {
		q.ActorID, q.RootID, q.MaxDepth = uuid.New(), r, -1
		return (&app.NativeHierarchyService{Projection: snapshot, Membership: fresh}).Hierarchy(ctx, q)
	}
	rows := func(p *app.HierarchyPage) map[uuid.UUID][]uuid.UUID {
		out := map[uuid.UUID][]uuid.UUID{}
		for _, room := range p.Rooms {
			out[room.Node.ID] = room.Children
		}
		return out
	}

	page, err := hierarchy(freshMembership{}, app.HierarchyQuery{})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{r, b, d, c}, []uuid.UUID{page.Rooms[0].Node.ID, page.Rooms[1].Node.ID, page.Rooms[2].Node.ID, page.Rooms[3].Node.ID})
	require.Equal(t, map[uuid.UUID][]uuid.UUID{r: {b, d}, b: {c}, d: nil, c: nil}, rows(page))

	page, err = hierarchy(freshMembership{b: {RoomID: b, Readable: true, Joined: false, ExplicitLeft: true}}, app.HierarchyQuery{})
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID][]uuid.UUID{r: {d}, d: nil, c: nil}, rows(page), "a child left since the projection disappears as a row and as its parent's edge")

	page, err = hierarchy(freshMembership{d: {RoomID: d}}, app.HierarchyQuery{Limit: 1})
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID][]uuid.UUID{r: {b}}, rows(page), "an edge to a room off this page still follows the fresh verdict")
	require.Equal(t, r, *page.Next)

	denied := freshMembership{r: {RoomID: r}}
	_, err = hierarchy(denied, app.HierarchyQuery{})
	require.ErrorIs(t, err, domain.ErrNotFound, "a root denied since the projection denies the whole page")
	_, err = hierarchy(denied, app.HierarchyQuery{After: &r, Limit: 1})
	require.ErrorIs(t, err, domain.ErrNotFound, "including a continuation page that does not contain the root")

	left := freshMembership{r: {RoomID: r, Readable: true, Joined: false, ExplicitLeft: true, JoinedCount: 3}}
	page, err = hierarchy(left, app.HierarchyQuery{})
	require.NoError(t, err)
	require.Len(t, page.Rooms, 1, "a root left since the projection is summarized alone")
	require.Equal(t, r, page.Rooms[0].Node.ID)
	require.Empty(t, page.Rooms[0].Children)
	require.Nil(t, page.Next)
	_, err = hierarchy(left, app.HierarchyQuery{After: &r})
	require.ErrorIs(t, err, app.ErrHierarchyAnchorGone, "its continuation restarts")

	gone := uuid.New()
	_, err = hierarchy(freshMembership{}, app.HierarchyQuery{After: &gone})
	require.ErrorIs(t, err, app.ErrHierarchyAnchorGone, "an anchor outside the current hierarchy restarts")
	_, err = (&app.NativeHierarchyService{Projection: snapshot, Membership: failingMembership{}}).Hierarchy(ctx, app.HierarchyQuery{RootID: r, MaxDepth: -1})
	require.Error(t, err)
	require.NotErrorIs(t, err, domain.ErrNotFound, "an unavailable verdict fails the request; it is not a denial")
}

// A limit above the hierarchy maximum of 500 is served as a full page of 500 with a continuation anchor, never refused;
// paging by the anchor reaches every room once (S23-LIST-PAGE-500).
func TestHierarchyServesTheMaximumPageAndPagesThroughTheRest(t *testing.T) {
	ctx := context.Background()
	root := uuid.New()
	at := time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)
	nodes := []app.ProjectedNode{{ID: root, EntityType: "space", Readable: true, Joined: true, CreatedAt: at}}
	want := map[uuid.UUID]bool{root: true}
	for i := 1; i <= 620; i++ {
		id := uuid.New()
		want[id] = true
		nodes = append(nodes, app.ProjectedNode{ID: id, EntityType: "room", ProjectedParentID: &root, Readable: true, Joined: true, CreatedAt: at.Add(time.Duration(i) * time.Second)})
	}
	service := &app.NativeHierarchyService{Projection: snapshotProjection{nodes}, Membership: freshMembership{}}
	seen := map[uuid.UUID]int{}
	var after *uuid.UUID
	var sizes []int
	for {
		page, err := service.Hierarchy(ctx, app.HierarchyQuery{ActorID: uuid.New(), RootID: root, MaxDepth: -1, Limit: 100000, After: after})
		require.NoError(t, err)
		sizes = append(sizes, len(page.Rooms))
		for _, room := range page.Rooms {
			seen[room.Node.ID]++
		}
		if page.Next == nil {
			break
		}
		after = page.Next
	}
	require.Equal(t, []int{500, 121}, sizes)
	require.Len(t, seen, len(want))
	for id := range want {
		require.Equal(t, 1, seen[id])
	}
}
