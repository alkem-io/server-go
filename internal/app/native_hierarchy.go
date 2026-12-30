package app

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// NativeHierarchyService answers GET /v1/rooms/{roomId}/hierarchy (package M6) over the collapsed projection of
// projection contract 4467c31 §2/§6: current READ on the root, breadth first over joined projected nodes in a
// deterministic order, summaries from the canonical sanitized projection. No hidden node, count or summary fills a gap.
// A page reads the root's frame (its Matrix spaces) and then only the rooms it serves, level by level from the anchor.
type NativeHierarchyService struct {
	Tree       HierarchyTreeRepository
	Projection NativeProjectionRepository
	Membership NativeMembershipRepository
}

type HierarchyQuery struct {
	ActorID       uuid.UUID
	RootID        uuid.UUID
	MaxDepth      int // < 0 = unbounded
	SuggestedOnly bool
	Limit         int
	After         *uuid.UUID // continuation anchor, from the adapter's actor/root/depth/suggested-bound token
}

type HierarchyRoom struct {
	Node          ProjectedNode
	IsSpace       bool
	JoinedCount   int
	WorldReadable bool
	Children      []uuid.UUID // collapsed joined children, for m.space.child children_state
}

type HierarchyPage struct {
	Rooms []HierarchyRoom
	Next  *uuid.UUID // anchor for the next page; nil = complete
}

// HierarchyNode is one structural row of a hierarchy read: the root, a Matrix space below it, the anchor room, or a
// room of a group. Readable and Joined are the projection's visibility test.
type HierarchyNode struct {
	ID          uuid.UUID
	SpaceParent uuid.UUID // the nearest Matrix space above it, below the root; uuid.Nil for the root
	CreatedAt   time.Time
	IsSpace     bool
	IsRoot      bool
	Projected   bool // a room or a Matrix space
	Readable    bool
	Joined      bool
	Owner       int // a group room: the position of its group's owner in the request
}

// HierarchyRoomsQuery reads the rooms of groups in hierarchy order (Owner, CreatedAt, ID) after the keyset, at most
// Limit of them (0 reads all). Groups[i] belongs to the owner at position Owners[i].
type HierarchyRoomsQuery struct {
	ActorID uuid.UUID
	Groups  []uuid.UUID
	Owners  []int
	After   *HierarchyNode
	Limit   int
}

// HierarchyTreeRepository reads the hierarchy's frame (the root, the Matrix spaces below it and the anchor room) and the
// rooms of a page; each read asks READ for the rows it returns only.
type HierarchyTreeRepository interface {
	HierarchySpaces(ctx context.Context, actor, root uuid.UUID, anchor *uuid.UUID) ([]HierarchyNode, error)
	HierarchyRooms(ctx context.Context, query HierarchyRoomsQuery) ([]HierarchyNode, error)
}

// ErrHierarchyAnchorGone restarts pagination: the anchor is no longer in the caller's current hierarchy.
var ErrHierarchyAnchorGone = errors.New("hierarchy anchor is no longer visible")

// The hierarchy names its own page maximum like the other lists: 500 rooms, a larger limit is a full page and a next_batch.
const hierarchyPageLimit = 500

func (s *NativeHierarchyService) Hierarchy(ctx context.Context, q HierarchyQuery) (*HierarchyPage, error) {
	frame, err := s.Tree.HierarchySpaces(ctx, q.ActorID, q.RootID, q.After)
	if err != nil {
		return nil, fmt.Errorf("hierarchy %s: %w", q.RootID, err)
	}
	t := newHierarchyTree(frame, q.RootID)
	if !t.root.Readable {
		return nil, fmt.Errorf("hierarchy %s: %w", q.RootID, domain.ErrNotFound)
	}
	page, more, err := s.order(ctx, t, q)
	if err != nil {
		return nil, err
	}
	if err := s.children(ctx, t, q.ActorID, page); err != nil {
		return nil, err
	}
	childIDs := t.full
	fresh, err := s.freshVerdicts(ctx, q, page, childIDs)
	if err != nil {
		return nil, err
	}
	// The membership verdict is fresher than the projection read and only narrows it: a root no longer readable
	// denies the whole page, a root left since is summarized alone, and rows and edges keep only rooms still
	// readable and joined.
	if m, ok := fresh[q.RootID]; !ok || !m.Readable {
		return nil, fmt.Errorf("hierarchy %s: %w", q.RootID, domain.ErrNotFound)
	} else if !m.Joined {
		if q.After != nil {
			return nil, ErrHierarchyAnchorGone
		}
		return s.summarize(ctx, q, []HierarchyRoom{{JoinedCount: m.JoinedCount}}, []uuid.UUID{q.RootID})
	}
	rooms, ids := servedHierarchyRows(page, childIDs, fresh)
	out, err := s.summarize(ctx, q, rooms, ids)
	if err == nil && more {
		next := page[len(page)-1]
		out.Next = &next
	}
	return out, err
}

// servedHierarchyRows keeps the page's rooms and edges the fresh verdict still shows readable and joined.
func servedHierarchyRows(page []uuid.UUID, childIDs map[uuid.UUID][]uuid.UUID, fresh map[uuid.UUID]RoomMembership) ([]HierarchyRoom, []uuid.UUID) {
	visible := func(id uuid.UUID) bool { m, ok := fresh[id]; return ok && m.Readable && m.Joined }
	rooms, ids := make([]HierarchyRoom, 0, len(page)), make([]uuid.UUID, 0, len(page))
	for _, id := range page {
		if !visible(id) {
			continue
		}
		children := slices.DeleteFunc(slices.Clone(childIDs[id]), func(c uuid.UUID) bool { return !visible(c) })
		rooms = append(rooms, HierarchyRoom{JoinedCount: fresh[id].JoinedCount, Children: children})
		ids = append(ids, id)
	}
	return rooms, ids
}

// summarize completes the served rows from the canonical projection (name, topic, avatar, creation) and the public
// verdict; a row the projection no longer returns is dropped.
func (s *NativeHierarchyService) summarize(ctx context.Context, q HierarchyQuery, rooms []HierarchyRoom, ids []uuid.UUID) (*HierarchyPage, error) {
	page := &HierarchyPage{Rooms: make([]HierarchyRoom, 0, len(rooms))}
	if len(ids) == 0 {
		return page, nil
	}
	nodes, err := s.Projection.ProjectedNodes(ctx, ProjectionQuery{ActorID: q.ActorID, IDs: ids})
	if err != nil {
		return nil, fmt.Errorf("hierarchy %s: %w", q.RootID, err)
	}
	byID := make(map[uuid.UUID]ProjectedNode, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	for i, id := range ids {
		if n, ok := byID[id]; ok && n.Readable {
			rooms[i].Node, rooms[i].IsSpace = n, n.IsSpace
			page.Rooms = append(page.Rooms, rooms[i])
		}
	}
	return page, s.annotateWorldReadable(ctx, page)
}

func (s *NativeHierarchyService) annotateWorldReadable(ctx context.Context, page *HierarchyPage) error {
	ids := make([]uuid.UUID, len(page.Rooms))
	for i, room := range page.Rooms {
		ids[i] = room.Node.ID
	}
	readable, err := s.Projection.WorldReadable(ctx, ids)
	if err != nil {
		return fmt.Errorf("hierarchy history visibility: %w", err)
	}
	for i := range page.Rooms {
		page.Rooms[i].WorldReadable = readable[ids[i]]
	}
	return nil
}

// hierarchyPage cuts the keyset page after the anchor; more reports rooms beyond it.
func hierarchyPage(order []uuid.UUID, q HierarchyQuery) ([]uuid.UUID, bool, error) {
	start := 0
	if q.After != nil {
		i := slices.Index(order, *q.After)
		if i < 0 {
			return nil, false, ErrHierarchyAnchorGone
		}
		start = i + 1
	}
	limit := hierarchyLimit(q.Limit)
	end := min(start+limit, len(order))
	return order[start:end], end < len(order), nil
}

func hierarchyLimit(limit int) int {
	if limit <= 0 || limit > hierarchyPageLimit {
		return hierarchyPageLimit
	}
	return limit
}

// freshVerdicts asks membership once for the root, the page's rooms and every child its rows name as an edge.
func (s *NativeHierarchyService) freshVerdicts(ctx context.Context, q HierarchyQuery, page []uuid.UUID, childIDs map[uuid.UUID][]uuid.UUID) (map[uuid.UUID]RoomMembership, error) {
	ids := []uuid.UUID{q.RootID}
	seen := map[uuid.UUID]bool{q.RootID: true}
	for _, id := range page {
		for _, c := range append([]uuid.UUID{id}, childIDs[id]...) {
			if !seen[c] {
				seen[c] = true
				ids = append(ids, c)
			}
		}
	}
	memberships, err := s.Membership.Memberships(ctx, RoomMembershipQuery{ActorID: q.ActorID, RoomIDs: ids})
	if err != nil {
		return nil, fmt.Errorf("hierarchy %s: memberships: %w", q.RootID, err)
	}
	fresh := make(map[uuid.UUID]RoomMembership, len(memberships))
	for _, m := range memberships {
		fresh[m.RoomID] = m
	}
	return fresh, nil
}

// order is the page of the breadth-first room order below the root after the anchor, read level by level: a level's
// parents are the visible spaces of the level above, its rooms are read from the anchor on, a page's worth at a time.
// A READ-but-left root is summarized alone, and suggested_only yields the root alone because no child is declared
// suggested.
func (s *NativeHierarchyService) order(ctx context.Context, t *hierarchyTree, q HierarchyQuery) ([]uuid.UUID, bool, error) {
	if q.SuggestedOnly || t.levels == nil {
		return hierarchyPage([]uuid.UUID{q.RootID}, q)
	}
	level, from, after, err := t.resume(q.After, q.MaxDepth)
	if err != nil {
		return nil, false, err
	}
	limit := hierarchyLimit(q.Limit)
	var page []uuid.UUID
	if q.After == nil {
		page = append(page, q.RootID)
	}
	for ; len(page) <= limit && level <= len(t.levels) && (q.MaxDepth < 0 || level <= q.MaxDepth); level++ {
		got, err := s.levelChildren(ctx, t, q.ActorID, t.levels[level-1], from, after, page, limit+1-len(page))
		if err != nil {
			return nil, false, err
		}
		page = append(page, got...)
		from, after = 0, nil
	}
	if len(page) > limit {
		return page[:limit], true, nil
	}
	return page, false, nil
}

// levelChildren serves the next need children of parents[from:] after the keyset. When every one of those parents is
// on this page, its children_state needs all its children anyway, so they are read once in full and served from there.
func (s *NativeHierarchyService) levelChildren(ctx context.Context, t *hierarchyTree, actor uuid.UUID, parents []uuid.UUID,
	from int, after *HierarchyNode, page []uuid.UUID, need int,
) ([]uuid.UUID, error) {
	if after != nil || slices.ContainsFunc(parents[from:], func(p uuid.UUID) bool { return !slices.Contains(page, p) }) {
		return s.levelPage(ctx, t, actor, parents, from, after, need)
	}
	if err := s.readChildren(ctx, t, actor, parents[from:]); err != nil {
		return nil, err
	}
	var out []uuid.UUID
	for _, parent := range parents[from:] {
		out = append(out, t.full[parent][:min(len(t.full[parent]), need-len(out))]...)
	}
	return out, nil
}

// levelPage serves the next visible children of parents[from:] in order, at most need of them. Rooms are read a span
// at a time from the keyset; a span holding rooms the reader cannot see is followed by one twice as long.
func (s *NativeHierarchyService) levelPage(ctx context.Context, t *hierarchyTree, actor uuid.UUID, parents []uuid.UUID,
	from int, after *HierarchyNode, need int,
) ([]uuid.UUID, error) {
	groups, owners := t.groupsOf(parents[from:], from)
	m := newChildMerge(t, parents, from, after, need)
	for span := need; ; span *= 2 {
		rooms, err := s.Tree.HierarchyRooms(ctx, HierarchyRoomsQuery{ActorID: actor, Groups: groups, Owners: owners, After: m.last, Limit: span})
		if err != nil {
			return nil, fmt.Errorf("hierarchy rooms: %w", err)
		}
		for _, room := range rooms {
			if m.room(room) {
				return m.out, nil
			}
		}
		if len(rooms) < span {
			m.finish()
			return m.out, nil
		}
	}
}

// children completes t.full with every visible child of each space on the page, for its children_state.
func (s *NativeHierarchyService) children(ctx context.Context, t *hierarchyTree, actor uuid.UUID, page []uuid.UUID) error {
	spaces := slices.DeleteFunc(slices.Clone(page), func(id uuid.UUID) bool { _, ok := t.level[id]; return !ok })
	return s.readChildren(ctx, t, actor, spaces)
}

// readChildren reads, in one statement, the complete visible child lists of the spaces not read yet.
func (s *NativeHierarchyService) readChildren(ctx context.Context, t *hierarchyTree, actor uuid.UUID, spaces []uuid.UUID) error {
	spaces = slices.DeleteFunc(slices.Clone(spaces), func(id uuid.UUID) bool { _, read := t.full[id]; return read })
	if len(spaces) == 0 {
		return nil
	}
	groups, owners := t.groupsOf(spaces, 0)
	rooms, err := s.Tree.HierarchyRooms(ctx, HierarchyRoomsQuery{ActorID: actor, Groups: groups, Owners: owners})
	if err != nil {
		return fmt.Errorf("hierarchy children: %w", err)
	}
	m := newChildMerge(t, spaces, 0, nil, math.MaxInt)
	for _, room := range rooms {
		m.room(room)
	}
	m.finish()
	for _, id := range spaces {
		t.full[id] = nil
	}
	for i, id := range m.out {
		t.full[spaces[m.owners[i]]] = append(t.full[spaces[m.owners[i]]], id)
	}
	return nil
}

// hierarchyTree is the root's frame as the collapsed projection sees it: each visible space hangs under the nearest
// visible space above it, and the rooms below a hidden space belong to that same visible space.
type hierarchyTree struct {
	root   HierarchyNode
	anchor *HierarchyNode
	nodes  map[uuid.UUID]HierarchyNode
	owner  map[uuid.UUID]uuid.UUID       // a space below the root: the visible space its rooms belong to
	kids   map[uuid.UUID][]HierarchyNode // a visible space: its visible child spaces in collapsed order
	groups map[uuid.UUID][]uuid.UUID     // a visible space: itself and the hidden spaces that collapse into it
	levels [][]uuid.UUID                 // the visible spaces by depth, breadth first; nil when nothing hangs below
	level  map[uuid.UUID]int             // a visible space: its depth
	full   map[uuid.UUID][]uuid.UUID     // a space whose children were read in full: its visible children
}

func newHierarchyTree(frame []HierarchyNode, root uuid.UUID) *hierarchyTree {
	t := &hierarchyTree{nodes: make(map[uuid.UUID]HierarchyNode, len(frame)), owner: map[uuid.UUID]uuid.UUID{},
		kids: map[uuid.UUID][]HierarchyNode{}, groups: map[uuid.UUID][]uuid.UUID{}, level: map[uuid.UUID]int{},
		full: map[uuid.UUID][]uuid.UUID{}}
	for _, n := range frame {
		switch {
		case n.ID == root:
			t.root = n
		case !n.IsSpace:
			anchor := n
			t.anchor = &anchor
			continue
		}
		t.nodes[n.ID] = n
	}
	if t.root.Readable && t.root.Joined && t.root.IsSpace {
		t.collapse(root)
	}
	return t
}

// collapse hangs each visible space under the nearest visible space above it, gathers each visible space's group
// and lists the visible spaces by depth.
func (t *hierarchyTree) collapse(root uuid.UUID) {
	t.owner[root] = root
	for id := range t.nodes {
		t.ownerOf(id)
	}
	for id, n := range t.nodes {
		owner, ok := t.owner[id]
		if !ok || id == root {
			continue
		}
		if owner == id {
			parent := t.owner[n.SpaceParent]
			t.kids[parent] = append(t.kids[parent], n)
		}
		t.groups[owner] = append(t.groups[owner], id)
	}
	for _, kids := range t.kids {
		slices.SortFunc(kids, compareHierarchyKey)
	}
	t.groups[root] = append(t.groups[root], root)
	for level := []uuid.UUID{root}; len(level) > 0; {
		next := []uuid.UUID{}
		for _, id := range level {
			t.level[id] = len(t.levels)
			for _, kid := range t.kids[id] {
				next = append(next, kid.ID)
			}
		}
		t.levels = append(t.levels, level)
		level = next
	}
}

// ownerOf resolves, once per space, the visible space its rooms belong to: itself when visible, else its parent's.
func (t *hierarchyTree) ownerOf(id uuid.UUID) (uuid.UUID, bool) {
	if owner, ok := t.owner[id]; ok {
		return owner, true
	}
	n, ok := t.nodes[id]
	if !ok || n.SpaceParent == uuid.Nil {
		return uuid.Nil, false
	}
	parent, ok := t.ownerOf(n.SpaceParent)
	if !ok {
		return uuid.Nil, false
	}
	owner := parent
	if n.Readable && n.Joined {
		owner = id
	}
	t.owner[id] = owner
	return owner, true
}

// groupsOf lists the groups whose rooms are the children of parents, each tagged with its parent's position.
func (t *hierarchyTree) groupsOf(parents []uuid.UUID, first int) ([]uuid.UUID, []int) {
	var groups []uuid.UUID
	var owners []int
	for i, parent := range parents {
		for _, g := range t.groups[parent] {
			groups, owners = append(groups, g), append(owners, first+i)
		}
	}
	return groups, owners
}

// resume locates the anchor in the current order: the level it is on, its parent's position there and the keyset
// within that parent. An anchor that is not a visible node of this hierarchy, or lies below max_depth, restarts
// pagination.
func (t *hierarchyTree) resume(after *uuid.UUID, maxDepth int) (int, int, *HierarchyNode, error) {
	if after == nil || *after == t.root.ID {
		return 1, 0, nil, nil
	}
	var anchor HierarchyNode
	var parent uuid.UUID
	if _, ok := t.level[*after]; ok {
		anchor = t.nodes[*after]
		parent = t.owner[anchor.SpaceParent]
	} else if a := t.anchor; a != nil && a.ID == *after && a.Projected && a.Visible() {
		owner, ok := t.owner[a.SpaceParent]
		if !ok {
			return 0, 0, nil, ErrHierarchyAnchorGone
		}
		anchor, parent = *a, owner
	} else {
		return 0, 0, nil, ErrHierarchyAnchorGone
	}
	level := t.level[parent] + 1
	if maxDepth >= 0 && level > maxDepth {
		return 0, 0, nil, ErrHierarchyAnchorGone
	}
	anchor.Owner = slices.Index(t.levels[level-1], parent)
	return level, anchor.Owner, &anchor, nil
}

func compareHierarchyKey(a, b HierarchyNode) int {
	return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), bytes.Compare(a.ID[:], b.ID[:]))
}

// childMerge interleaves, per parent, its visible child spaces with its rooms as they are read, in collapsed order
// (created_at, id), from the keyset on, until need children are served.
type childMerge struct {
	t       *hierarchyTree
	parents []uuid.UUID
	parent  int            // the parent being served
	space   int            // its next child space
	last    *HierarchyNode // the keyset: the anchor, then the last room read
	need    int
	out     []uuid.UUID
	owners  []int // the parent position of each served child
}

func newChildMerge(t *hierarchyTree, parents []uuid.UUID, from int, after *HierarchyNode, need int) *childMerge {
	m := &childMerge{t: t, parents: parents, parent: from, last: after, need: need}
	if after != nil {
		kids := t.kids[parents[from]]
		m.space = len(kids)
		for i, kid := range kids {
			if compareHierarchyKey(kid, *after) > 0 {
				m.space = i
				break
			}
		}
	}
	return m
}

// room serves the child spaces before the room and then the room when visible; it reports a full page.
func (m *childMerge) room(room HierarchyNode) bool {
	for m.parent < room.Owner {
		if m.spaces(nil) {
			return true
		}
		m.parent, m.space = m.parent+1, 0
	}
	if m.spaces(&room) {
		return true
	}
	last := room
	m.last = &last
	if room.Visible() {
		m.serve(room.ID)
	}
	return len(m.out) >= m.need
}

// finish serves the child spaces left after the last room, for this parent and every later one.
func (m *childMerge) finish() {
	for ; m.parent < len(m.parents); m.parent, m.space = m.parent+1, 0 {
		if m.spaces(nil) {
			return
		}
	}
}

// spaces serves the current parent's child spaces ordered before bound (all of them when bound is nil).
func (m *childMerge) spaces(bound *HierarchyNode) bool {
	kids := m.t.kids[m.parents[m.parent]]
	for ; m.space < len(kids) && (bound == nil || compareHierarchyKey(kids[m.space], *bound) < 0); m.space++ {
		if len(m.out) >= m.need {
			return true
		}
		m.serve(kids[m.space].ID)
	}
	return len(m.out) >= m.need
}

func (m *childMerge) serve(id uuid.UUID) {
	m.out, m.owners = append(m.out, id), append(m.owners, m.parent)
}

// Visible is the projection's test for a hierarchy node: readable and joined.
func (n HierarchyNode) Visible() bool { return n.Readable && n.Joined }
