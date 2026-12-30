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

// structureTree is a structural snapshot read as the store reads it: spaces and rooms with the nearest space above each
// (parent) and the projection's visibility. Spaces and rooms come under the nearest visible space above them, rooms per
// parent in (owner, created_at, id) order after the keyset, at most the limit.
type structureTree struct {
	root     uuid.UUID
	parent   map[uuid.UUID]uuid.UUID
	space    map[uuid.UUID]bool
	visible  map[uuid.UUID]bool
	created  map[uuid.UUID]time.Time
	expanded *[]uuid.UUID // every space whose child spaces were read
	read     *int         // the rooms the room reads returned
}

func newStructureTree(root uuid.UUID, at time.Time) structureTree {
	return structureTree{root: root, parent: map[uuid.UUID]uuid.UUID{}, space: map[uuid.UUID]bool{root: true},
		visible: map[uuid.UUID]bool{root: true}, created: map[uuid.UUID]time.Time{root: at}}
}

// add puts a visible node under parent.
func (s structureTree) add(id, parent uuid.UUID, space bool, created time.Time) {
	s.parent[id], s.space[id], s.visible[id], s.created[id] = parent, space, true, created
}

// node is id as the store hands it over: under the nearest visible space above it, the root at the latest.
func (s structureTree) node(id uuid.UUID) app.HierarchyNode {
	parent := s.parent[id]
	for id != s.root && parent != s.root && !s.visible[parent] {
		parent = s.parent[parent]
	}
	return app.HierarchyNode{ID: id, SpaceParent: parent, CreatedAt: s.created[id], IsSpace: s.space[id], IsRoot: id == s.root,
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

func (s structureTree) HierarchyBelow(uuid.UUID) app.HierarchyBelow { return s }

func (s structureTree) Spaces(_ context.Context, parents []uuid.UUID) ([]app.HierarchyNode, error) {
	if s.expanded != nil {
		*s.expanded = append(*s.expanded, parents...)
	}
	var out []app.HierarchyNode
	for id := range s.created {
		if node := s.node(id); node.IsSpace && !node.IsRoot && node.Visible() && slices.Contains(parents, node.SpaceParent) {
			out = append(out, node)
		}
	}
	return out, nil
}

func (s structureTree) Rooms(_ context.Context, q app.HierarchyRoomsQuery) ([]app.HierarchyNode, error) {
	var rooms []app.HierarchyNode
	for id := range s.created {
		if room := s.node(id); !room.IsSpace && room.Visible() && slices.Contains(q.Parents, room.SpaceParent) {
			room.Owner = q.First + slices.Index(q.Parents, room.SpaceParent)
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
	rooms = rooms[:min(len(rooms), cmp.Or(q.Limit, len(rooms)))]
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
	tree := newStructureTree(r, at)
	tree.add(b, r, true, at.Add(time.Minute))
	tree.add(d, r, true, at.Add(2*time.Minute))
	tree.add(c, b, false, at.Add(3*time.Minute))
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

	// A node left since the projection gives up its slot: the page refills from the order and its anchor is the last
	// node served, never the one dropped.
	leftB := freshMembership{b: {RoomID: b, Readable: true, Joined: false, ExplicitLeft: true}}
	page, err = hierarchy(leftB, app.HierarchyQuery{Limit: 2})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{r, d}, []uuid.UUID{page.Rooms[0].Node.ID, page.Rooms[1].Node.ID})
	require.Equal(t, d, *page.Next, "the anchor is the last node served")
	page, err = hierarchy(leftB, app.HierarchyQuery{Limit: 2, After: page.Next})
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID][]uuid.UUID{c: nil}, rows(page))
	require.Nil(t, page.Next)
	// A page whose every node is left reads on until a node is served, and without one it ends with no anchor.
	leftBD := freshMembership{b: {RoomID: b, Readable: true}, d: {RoomID: d, Readable: true}}
	page, err = hierarchy(leftBD, app.HierarchyQuery{Limit: 1, After: &r})
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID][]uuid.UUID{c: nil}, rows(page))
	require.Nil(t, page.Next)
	leftBD[c] = app.RoomMembership{RoomID: c, Readable: true}
	page, err = hierarchy(leftBD, app.HierarchyQuery{Limit: 1, After: &r})
	require.NoError(t, err)
	require.Empty(t, page.Rooms)
	require.Nil(t, page.Next, "a tail of nodes no longer shown ends the list")
	page, err = hierarchy(leftBD, app.HierarchyQuery{Limit: 1})
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID][]uuid.UUID{r: {}}, rows(page), "the root alone; its children are all left")
	require.Nil(t, page.Next, "no phantom anchor after the last node served")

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
	read := 0
	tree := newStructureTree(root, at)
	tree.read = &read
	for i := 1; i <= 620; i++ {
		id := uuid.New()
		want[id] = true
		tree.add(id, root, false, at.Add(time.Duration(i)*time.Second))
		nodes = append(nodes, app.ProjectedNode{ID: id, EntityType: "room", Readable: true, Joined: true})
	}
	service := &app.NativeHierarchyService{Tree: tree, Projection: snapshotProjection{nodes}, Membership: freshMembership{}}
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
// creation times, nodes left since the projection) serves exactly the previous implementation's breadth-first order and
// children_state without the nodes left, page by page: every page but the last is full, its anchor is its last node, and
// the last page has none.
func TestHierarchyPagesMatchTheWholeTreeOrder(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	for seed := int64(1); seed <= 200; seed++ {
		r := rand.New(rand.NewSource(seed)) //nolint:gosec // a reproducible test fixture, not a secret
		s := newStructureTree(uuid.New(), at)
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
		left := freshMembership{}
		for id := range s.created {
			nodes = append(nodes, app.ProjectedNode{ID: id, Readable: true, Joined: true})
			if id != s.root && r.Intn(5) == 0 {
				left[id] = app.RoomMembership{RoomID: id, Readable: true, ExplicitLeft: true}
			}
		}
		maxDepth := r.Intn(5) - 1
		order, children := s.collapsed(maxDepth)
		served := func(id uuid.UUID) bool { _, gone := left[id]; return !gone }
		want := slices.DeleteFunc(slices.Clone(order), func(id uuid.UUID) bool { return !served(id) })
		service := &app.NativeHierarchyService{Tree: s, Projection: snapshotProjection{nodes}, Membership: left}
		for _, limit := range []int{1, 2, 3, 1 + r.Intn(7)} {
			var got []uuid.UUID
			var after *uuid.UUID
			for pages := 0; ; pages++ {
				require.Less(t, pages, 100, "seed %d: paging ends", seed)
				page, err := service.Hierarchy(ctx, app.HierarchyQuery{ActorID: uuid.New(), RootID: s.root, MaxDepth: maxDepth, Limit: limit, After: after})
				require.NoError(t, err, "seed %d", seed)
				require.NotEmpty(t, page.Rooms, "seed %d: an anchor is followed by a node served, never a phantom page", seed)
				for _, room := range page.Rooms {
					got = append(got, room.Node.ID)
					kids := slices.DeleteFunc(slices.Clone(children[room.Node.ID]), func(id uuid.UUID) bool { return !served(id) })
					require.Equal(t, len(kids), len(room.Children), "seed %d: children_state of %s", seed, room.Node.ID)
					for i, child := range room.Children {
						require.Equal(t, kids[i], child, "seed %d", seed)
					}
				}
				if page.Next == nil {
					break
				}
				require.Len(t, page.Rooms, limit, "seed %d: a page with a next page is full", seed)
				require.Equal(t, page.Rooms[len(page.Rooms)-1].Node.ID, *page.Next, "seed %d: the anchor is the last node served", seed)
				after = page.Next
			}
			require.Equal(t, want, got, "seed %d (max_depth %d, limit %d): every node served once, in order", seed, maxDepth, limit)
		}
	}
}

// changingTree is a structureTree that changes once, right after the first room read of a request, and records the
// anchors the root read was asked for.
type changingTree struct {
	structureTree
	change  func()
	anchors *[]*uuid.UUID
}

func (c changingTree) HierarchyRoot(ctx context.Context, actor, root uuid.UUID, anchor *uuid.UUID) ([]app.HierarchyNode, error) {
	*c.anchors = append(*c.anchors, anchor)
	return c.structureTree.HierarchyRoot(ctx, actor, root, anchor)
}

func (c changingTree) HierarchyBelow(uuid.UUID) app.HierarchyBelow { return c }

func (c changingTree) Rooms(ctx context.Context, q app.HierarchyRoomsQuery) ([]app.HierarchyNode, error) {
	rooms, err := c.structureTree.Rooms(ctx, q)
	c.change()
	return rooms, err
}

// A room that loses READ, or is removed, between two reads of one request gives up its place and never fails that
// request: only the anchor the client sent is checked, once, and next_batch is the last room served. Root → {x, y},
// two rooms in creation order, limit 1; x changes after the first room read, and the fresh verdict no longer shows it.
func TestHierarchyRoomChangedBetweenReadsGivesUpItsPlace(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	for name, change := range map[string]func(s structureTree, x uuid.UUID){
		"READ revoked": func(s structureTree, x uuid.UUID) { s.visible[x] = false },
		"removed":      func(s structureTree, x uuid.UUID) { delete(s.created, x) },
	} {
		root, x, y := uuid.New(), uuid.New(), uuid.New()
		s := newStructureTree(root, at)
		s.add(x, root, false, at.Add(time.Second))
		s.add(y, root, false, at.Add(2*time.Second))
		changed := false
		var anchors []*uuid.UUID
		tree := changingTree{structureTree: s, anchors: &anchors, change: func() {
			if !changed {
				changed = true
				change(s, x)
			}
		}}
		nodes := []app.ProjectedNode{{ID: root, Readable: true, Joined: true}, {ID: x, Readable: true, Joined: true}, {ID: y, Readable: true, Joined: true}}
		service := &app.NativeHierarchyService{Tree: tree, Projection: snapshotProjection{nodes}, Membership: freshMembership{x: {RoomID: x}}}
		served := func(page *app.HierarchyPage) []uuid.UUID {
			ids := make([]uuid.UUID, len(page.Rooms))
			for i, room := range page.Rooms {
				ids[i] = room.Node.ID
			}
			return ids
		}

		page, err := service.Hierarchy(ctx, app.HierarchyQuery{ActorID: uuid.New(), RootID: root, MaxDepth: -1, Limit: 1})
		require.NoError(t, err, "%s: a request never refuses an anchor the client did not send", name)
		require.True(t, changed, name)
		require.Equal(t, []uuid.UUID{root}, served(page), name)
		require.Equal(t, []uuid.UUID{y}, page.Rooms[0].Children, name)
		require.Equal(t, root, *page.Next, "%s: next_batch is the last room served", name)
		require.Equal(t, []*uuid.UUID{nil}, anchors, "%s: the root read is asked for the client's anchor alone", name)

		page, err = service.Hierarchy(ctx, app.HierarchyQuery{ActorID: uuid.New(), RootID: root, MaxDepth: -1, Limit: 1, After: page.Next})
		require.NoError(t, err, name)
		require.Equal(t, []uuid.UUID{y}, served(page), name)
		require.Nil(t, page.Next, "%s: no next_batch after the last room", name)
	}
}

// Everything that decides whether a node is served is decided inside the round, so a node the membership verdict admits
// and the projection no longer shows readable gives up its slot to the next one, and its parent's children_state does
// not name it either: limit 1, rooms A, B and C below the root; A loses READ between the membership verdict and the
// projection. The root names B and C alone; after the root, B is served and next_batch is B, never an empty page.
func TestHierarchyNodeTheProjectionDropsGivesUpItsSlot(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	root, a, b, c, d := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	s := newStructureTree(root, at)
	for i, id := range []uuid.UUID{a, b, c, d} { // the projection returns no row for D
		s.add(id, root, false, at.Add(time.Duration(i+1)*time.Second))
	}
	nodes := []app.ProjectedNode{{ID: root, Readable: true, Joined: true}, {ID: a, Joined: true}, {ID: b, Readable: true, Joined: true},
		{ID: c, Readable: true, Joined: true}}
	service := &app.NativeHierarchyService{Tree: s, Projection: snapshotProjection{nodes}, Membership: freshMembership{}}
	page, err := service.Hierarchy(ctx, app.HierarchyQuery{ActorID: uuid.New(), RootID: root, MaxDepth: -1, Limit: 1})
	require.NoError(t, err)
	require.Len(t, page.Rooms, 1)
	require.Equal(t, root, page.Rooms[0].Node.ID)
	require.Equal(t, []uuid.UUID{b, c}, page.Rooms[0].Children, "a child the projection drops or does not return is not named")
	require.Equal(t, root, *page.Next)
	page, err = service.Hierarchy(ctx, app.HierarchyQuery{ActorID: uuid.New(), RootID: root, MaxDepth: -1, Limit: 1, After: page.Next})
	require.NoError(t, err)
	require.Len(t, page.Rooms, 1)
	require.Equal(t, b, page.Rooms[0].Node.ID)
	require.Equal(t, b, *page.Next, "next_batch is the room served")
	page, err = service.Hierarchy(ctx, app.HierarchyQuery{ActorID: uuid.New(), RootID: root, MaxDepth: -1, Limit: 1, After: page.Next})
	require.NoError(t, err)
	require.Len(t, page.Rooms, 1)
	require.Equal(t, c, page.Rooms[0].Node.ID)
	require.Nil(t, page.Next)
}

// A page reads the child spaces of the spaces it serves or continues through, never deeper (alkem-io/server-go#237):
// root → {r1, r2, A}, A → {a1, B}, B → {b1, C}, C → {c1}, in creation order.
func TestHierarchyPageReadsNoSpaceBelowItsOwn(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	root, r1, r2, a, a1, b, b1, c, c1 := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	s := newStructureTree(root, at)
	s.expanded = &[]uuid.UUID{}
	nodes := append(make([]app.ProjectedNode, 0, 9), app.ProjectedNode{ID: root, Readable: true, Joined: true})
	for i, n := range []struct{ id, parent uuid.UUID }{{r1, root}, {r2, root}, {a, root}, {a1, a}, {b, a}, {b1, b}, {c, b}, {c1, c}} {
		s.add(n.id, n.parent, n.id == a || n.id == b || n.id == c, at.Add(time.Duration(i+1)*time.Second))
		nodes = append(nodes, app.ProjectedNode{ID: n.id, Readable: true, Joined: true})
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
	require.Equal(t, []uuid.UUID{root}, expanded, "the root's children; A, the node after the page, is admitted without reading its children")
	served, expanded = page(&r2)
	require.Equal(t, []uuid.UUID{a, a1, b}, served)
	require.ElementsMatch(t, []uuid.UUID{root, a, b}, expanded, "the spaces served and continued through; never C below B")
	served, expanded = page(&b)
	require.Equal(t, []uuid.UUID{b1, c, c1}, served)
	require.ElementsMatch(t, []uuid.UUID{root, a, b, c}, expanded, "the levels above place the page; C is served")
}
