package app_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"math/rand"
	"slices"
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

// snapshotTree serves the hierarchy reads from the same snapshot as the SQL does: the root with the anchor, the spaces
// directly below given spaces, and the rooms of groups in (owner, created_at, id) order after the keyset, cut to the
// span. No snapshot here hides a space, so a node's collapsed parent is also the nearest space above it.
type snapshotTree struct {
	nodes []app.ProjectedNode
	read  *int // rooms the reads returned, each one evaluated
}

func (s snapshotTree) node(n app.ProjectedNode) app.HierarchyNode {
	out := app.HierarchyNode{ID: n.ID, CreatedAt: n.CreatedAt, IsSpace: n.EntityType == "space", Projected: true,
		Readable: n.Readable, Joined: n.Joined}
	if n.ProjectedParentID != nil {
		out.SpaceParent = *n.ProjectedParentID
	}
	return out
}

func (s snapshotTree) HierarchyRoot(_ context.Context, _, root uuid.UUID, anchor *uuid.UUID) ([]app.HierarchyNode, error) {
	var out []app.HierarchyNode
	for _, n := range s.nodes {
		if node := s.node(n); n.ID == root || anchor != nil && n.ID == *anchor {
			node.IsRoot = n.ID == root
			out = append(out, node)
		}
	}
	return out, nil
}

func (s snapshotTree) HierarchySpaces(_ context.Context, _ uuid.UUID, parents []uuid.UUID) ([]app.HierarchyNode, error) {
	var out []app.HierarchyNode
	for _, n := range s.nodes {
		if node := s.node(n); node.IsSpace && slices.Contains(parents, node.SpaceParent) {
			out = append(out, node)
		}
	}
	return out, nil
}

func (s snapshotTree) HierarchyRooms(_ context.Context, q app.HierarchyRoomsQuery) ([]app.HierarchyNode, error) {
	owners := make(map[uuid.UUID]int, len(q.Groups))
	for i, group := range q.Groups {
		owners[group] = q.Owners[i]
	}
	var rooms []app.HierarchyNode
	for _, n := range s.nodes {
		node := s.node(n)
		if owner, ok := owners[node.SpaceParent]; ok && !node.IsSpace && node.SpaceParent != uuid.Nil {
			node.Owner = owner
			rooms = append(rooms, node)
		}
	}
	key := func(n app.HierarchyNode) int { return n.Owner }
	slices.SortFunc(rooms, func(a, b app.HierarchyNode) int {
		return cmp.Or(cmp.Compare(key(a), key(b)), a.CreatedAt.Compare(b.CreatedAt), bytes.Compare(a.ID[:], b.ID[:]))
	})
	if q.After != nil {
		rooms = slices.DeleteFunc(rooms, func(n app.HierarchyNode) bool {
			return cmp.Or(cmp.Compare(n.Owner, q.After.Owner), n.CreatedAt.Compare(q.After.CreatedAt), bytes.Compare(n.ID[:], q.After.ID[:])) <= 0
		})
	}
	if q.Limit > 0 && len(rooms) > q.Limit {
		rooms = rooms[:q.Limit]
	}
	if s.read != nil {
		*s.read += len(rooms)
	}
	return rooms, nil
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
	tree := snapshotTree{nodes: snapshot.nodes}
	hierarchy := func(fresh freshMembership, q app.HierarchyQuery) (*app.HierarchyPage, error) {
		q.ActorID, q.RootID, q.MaxDepth = uuid.New(), r, -1
		return (&app.NativeHierarchyService{Tree: tree, Projection: snapshot, Membership: fresh}).Hierarchy(ctx, q)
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
	_, err = (&app.NativeHierarchyService{Tree: tree, Projection: snapshot, Membership: failingMembership{}}).Hierarchy(ctx, app.HierarchyQuery{RootID: r, MaxDepth: -1})
	require.Error(t, err)
	require.NotErrorIs(t, err, domain.ErrNotFound, "an unavailable verdict fails the request; it is not a denial")
}

// A limit above the hierarchy maximum of 500 is served as a full page of 500 with a continuation anchor, never refused;
// paging by the anchor reaches every room once (alkem-io/server-go#237).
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
	read := 0
	service := &app.NativeHierarchyService{Tree: snapshotTree{nodes: nodes, read: &read}, Projection: snapshotProjection{nodes}, Membership: freshMembership{}}
	seen := map[uuid.UUID]int{}
	var after *uuid.UUID
	var sizes, reads []int
	for {
		read = 0
		page, err := service.Hierarchy(ctx, app.HierarchyQuery{ActorID: uuid.New(), RootID: root, MaxDepth: -1, Limit: 100000, After: after})
		require.NoError(t, err)
		sizes, reads = append(sizes, len(page.Rooms)), append(reads, read)
		for _, room := range page.Rooms {
			seen[room.Node.ID]++
		}
		if page.Next == nil {
			break
		}
		after = page.Next
	}
	require.Equal(t, []int{500, 121}, sizes)
	// The first page holds the root, whose children_state names every child, so every child is read once and the page
	// is served from that list; a page of rooms alone reads its rooms (and the one that would say more follow) only.
	require.Equal(t, []int{620, 121}, reads)
	require.Len(t, seen, len(want))
	for id := range want {
		require.Equal(t, 1, seen[id])
	}
}

// structureTree is a structural snapshot read as the SQL reads it: spaces and rooms with the nearest space above each
// (parent) and the projection's visibility; rooms come per group in (owner, created_at, id) order after the keyset.
type structureTree struct {
	root     uuid.UUID
	parent   map[uuid.UUID]uuid.UUID
	space    map[uuid.UUID]bool
	visible  map[uuid.UUID]bool
	created  map[uuid.UUID]time.Time
	expanded *[]uuid.UUID // every space whose child spaces were read
}

func (s structureTree) node(id uuid.UUID) app.HierarchyNode {
	return app.HierarchyNode{ID: id, SpaceParent: s.parent[id], CreatedAt: s.created[id], IsSpace: s.space[id], IsRoot: id == s.root,
		Projected: true, Readable: s.visible[id], Joined: s.visible[id]}
}

func (s structureTree) HierarchyRoot(_ context.Context, _, _ uuid.UUID, anchor *uuid.UUID) ([]app.HierarchyNode, error) {
	out := []app.HierarchyNode{s.node(s.root)}
	if anchor != nil && *anchor != s.root {
		if _, ok := s.created[*anchor]; ok {
			out = append(out, s.node(*anchor))
		}
	}
	return out, nil
}

func (s structureTree) HierarchySpaces(_ context.Context, _ uuid.UUID, parents []uuid.UUID) ([]app.HierarchyNode, error) {
	if s.expanded != nil {
		*s.expanded = append(*s.expanded, parents...)
	}
	var out []app.HierarchyNode
	for id := range s.created {
		if s.space[id] && id != s.root && slices.Contains(parents, s.parent[id]) {
			out = append(out, s.node(id))
		}
	}
	return out, nil
}

func (s structureTree) HierarchyRooms(_ context.Context, q app.HierarchyRoomsQuery) ([]app.HierarchyNode, error) {
	owners := make(map[uuid.UUID]int, len(q.Groups))
	for i, group := range q.Groups {
		owners[group] = q.Owners[i]
	}
	var rooms []app.HierarchyNode
	for id := range s.created {
		if owner, ok := owners[s.parent[id]]; ok && !s.space[id] {
			room := s.node(id)
			room.Owner = owner
			rooms = append(rooms, room)
		}
	}
	compare := func(a, b app.HierarchyNode) int {
		return cmp.Or(cmp.Compare(a.Owner, b.Owner), a.CreatedAt.Compare(b.CreatedAt), bytes.Compare(a.ID[:], b.ID[:]))
	}
	slices.SortFunc(rooms, compare)
	if q.After != nil {
		rooms = slices.DeleteFunc(rooms, func(n app.HierarchyNode) bool { return compare(n, *q.After) <= 0 })
	}
	if q.Limit > 0 && len(rooms) > q.Limit {
		rooms = rooms[:q.Limit]
	}
	return rooms, nil
}

// collapsed is the previous implementation's answer over the whole snapshot: each visible node hangs under the nearest
// visible space above it, children in (created_at, id) order, breadth first from the root down to maxDepth.
func (s structureTree) collapsed(maxDepth int) ([]uuid.UUID, map[uuid.UUID][]uuid.UUID) {
	children := map[uuid.UUID][]uuid.UUID{}
	for id := range s.created {
		if id == s.root || !s.visible[id] {
			continue
		}
		p := s.parent[id]
		for p != s.root && !s.visible[p] {
			p = s.parent[p]
		}
		children[p] = append(children[p], id)
	}
	for _, kids := range children {
		slices.SortFunc(kids, func(a, b uuid.UUID) int {
			return cmp.Or(s.created[a].Compare(s.created[b]), bytes.Compare(a[:], b[:]))
		})
	}
	order, depth := []uuid.UUID{s.root}, map[uuid.UUID]int{s.root: 0}
	for i := 0; i < len(order); i++ {
		if maxDepth >= 0 && depth[order[i]] >= maxDepth {
			continue
		}
		for _, kid := range children[order[i]] {
			depth[kid] = depth[order[i]] + 1
			order = append(order, kid)
		}
	}
	return order, children
}

// Paging through random hierarchies (hidden spaces whose rooms collapse upward, child spaces between rooms, equal
// creation times) serves exactly the previous implementation's breadth-first order and children_state, page by page.
func TestHierarchyPagesMatchTheWholeTreeOrder(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	for seed := int64(1); seed <= 200; seed++ {
		r := rand.New(rand.NewSource(seed)) //nolint:gosec // a reproducible test fixture, not a secret
		s := structureTree{root: uuid.New(), parent: map[uuid.UUID]uuid.UUID{}, space: map[uuid.UUID]bool{},
			visible: map[uuid.UUID]bool{}, created: map[uuid.UUID]time.Time{}}
		s.space[s.root], s.visible[s.root], s.created[s.root] = true, true, at
		spaces := []uuid.UUID{s.root}
		for i := 0; i < 1+r.Intn(12); i++ {
			id := uuid.New()
			s.parent[id], s.space[id], s.visible[id] = spaces[r.Intn(len(spaces))], true, r.Intn(4) != 0
			s.created[id] = at.Add(time.Duration(r.Intn(5)) * time.Second)
			spaces = append(spaces, id)
		}
		for i := 0; i < r.Intn(40); i++ {
			id := uuid.New()
			s.parent[id], s.visible[id], s.created[id] = spaces[r.Intn(len(spaces))], r.Intn(4) != 0, at.Add(time.Duration(r.Intn(5))*time.Second)
		}
		nodes := make([]app.ProjectedNode, 0, len(s.created))
		for id := range s.created {
			nodes = append(nodes, app.ProjectedNode{ID: id, Readable: true, Joined: true})
		}
		maxDepth, limit := r.Intn(5)-1, 1+r.Intn(7)
		want, children := s.collapsed(maxDepth)
		service := &app.NativeHierarchyService{Tree: s, Projection: snapshotProjection{nodes}, Membership: freshMembership{}}
		var got []uuid.UUID
		var after *uuid.UUID
		for pages := 0; ; pages++ {
			require.Less(t, pages, 100, "seed %d: paging ends", seed)
			page, err := service.Hierarchy(ctx, app.HierarchyQuery{ActorID: uuid.New(), RootID: s.root, MaxDepth: maxDepth, Limit: limit, After: after})
			require.NoError(t, err, "seed %d", seed)
			require.LessOrEqual(t, len(page.Rooms), limit)
			for _, room := range page.Rooms {
				got = append(got, room.Node.ID)
				require.Equal(t, len(children[room.Node.ID]), len(room.Children), "seed %d: children_state of %s", seed, room.Node.ID)
				for i, child := range room.Children {
					require.Equal(t, children[room.Node.ID][i], child, "seed %d", seed)
				}
			}
			if page.Next == nil {
				break
			}
			after = page.Next
		}
		require.Equal(t, want, got, "seed %d (max_depth %d, limit %d)", seed, maxDepth, limit)
	}
}

// A page reads the child spaces of the spaces it serves or continues through, never deeper (alkem-io/server-go#237):
// root → {r1, r2, A}, A → {a1, B}, B → {b1, C}, C → {c1}, in creation order.
func TestHierarchyPageReadsNoSpaceBelowItsOwn(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	root, r1, r2, a, a1, b, b1, c, c1 := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	s := structureTree{root: root, parent: map[uuid.UUID]uuid.UUID{r1: root, r2: root, a: root, a1: a, b: a, b1: b, c: b, c1: c},
		space: map[uuid.UUID]bool{root: true, a: true, b: true, c: true}, visible: map[uuid.UUID]bool{}, created: map[uuid.UUID]time.Time{},
		expanded: &[]uuid.UUID{}}
	nodes := make([]app.ProjectedNode, 0, 9)
	for i, id := range []uuid.UUID{root, r1, r2, a, a1, b, b1, c, c1} {
		s.visible[id], s.created[id] = true, at.Add(time.Duration(i)*time.Second)
		nodes = append(nodes, app.ProjectedNode{ID: id, Readable: true, Joined: true})
	}
	service := &app.NativeHierarchyService{Tree: s, Projection: snapshotProjection{nodes}, Membership: freshMembership{}}
	page := func(after *uuid.UUID) ([]uuid.UUID, []uuid.UUID) {
		*s.expanded = nil
		got, err := service.Hierarchy(ctx, app.HierarchyQuery{ActorID: uuid.New(), RootID: root, MaxDepth: -1, Limit: 3, After: after})
		require.NoError(t, err)
		ids := make([]uuid.UUID, len(got.Rooms))
		for i, room := range got.Rooms {
			ids[i] = room.Node.ID
		}
		return ids, *s.expanded
	}
	served, expanded := page(nil)
	require.Equal(t, []uuid.UUID{root, r1, r2}, served)
	require.Equal(t, []uuid.UUID{root}, expanded, "the root's children; A is the lookahead, its own spaces are not read")
	served, expanded = page(&r2)
	require.Equal(t, []uuid.UUID{a, a1, b}, served)
	require.ElementsMatch(t, []uuid.UUID{root, a, b}, expanded, "the spaces served and continued through; never C below B")
	served, expanded = page(&b)
	require.Equal(t, []uuid.UUID{b1, c, c1}, served)
	require.ElementsMatch(t, []uuid.UUID{root, a, b, c}, expanded, "the levels above place the page; C is served")
}
