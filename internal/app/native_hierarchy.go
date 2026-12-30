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

// NativeHierarchyService answers GET /v1/rooms/{roomId}/hierarchy over the collapsed projection (each visible node
// under the nearest visible space above it): current READ on the root, breadth first over joined projected nodes in a
// deterministic order, summaries from the canonical sanitized projection. No hidden node, count or summary fills a gap.
// A page reads the root and its anchor, the Matrix spaces a level at a time as far as the page and its place in the
// order need them, and the rooms of the spaces whose children it serves, level by level from the anchor.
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

// HierarchyNode is one structural row of a hierarchy read: the root, the anchor, a Matrix space below the root, or a
// room below a space. Readable and Joined are the projection's visibility test.
type HierarchyNode struct {
	ID          uuid.UUID
	SpaceParent uuid.UUID // the nearest Matrix space above it, below the root; uuid.Nil for the root
	CreatedAt   time.Time
	IsSpace     bool
	IsRoot      bool
	Projected   bool // a room or a Matrix space
	Readable    bool
	Joined      bool
	Owner       int // a room read below parents: the position of its parent (HierarchyRoomsQuery)
}

// HierarchyRoomsQuery reads the visible rooms that hang under Parents (visible spaces) in hierarchy order (Owner,
// CreatedAt, ID) after the keyset, at most Limit of them (0 reads all). A room's Owner is the position of its parent:
// Parents[i] is at position First+i.
type HierarchyRoomsQuery struct {
	Parents []uuid.UUID
	First   int
	After   *HierarchyNode
	Limit   int
}

// HierarchyTreeRepository reads the hierarchy's root and anchor, and opens the reader of the tree below the root; each
// read asks READ for the rows it reads only.
type HierarchyTreeRepository interface {
	HierarchyRoot(ctx context.Context, actor, root uuid.UUID, anchor *uuid.UUID) ([]HierarchyNode, error)
	HierarchyBelow(actor uuid.UUID) HierarchyBelow
}

// HierarchyBelow reads one request's tree below the root in the collapsed projection. Only visible nodes leave it: the
// spaces the reader cannot see, which it walks through to collapse, and the rooms it rejects stay in the store.
type HierarchyBelow interface {
	// Spaces reads the visible Matrix spaces that hang under each of parents, each with that parent as SpaceParent.
	Spaces(ctx context.Context, parents []uuid.UUID) ([]HierarchyNode, error)
	Rooms(ctx context.Context, query HierarchyRoomsQuery) ([]HierarchyNode, error)
}

// ErrHierarchyAnchorGone restarts pagination: the anchor is no longer in the caller's current hierarchy.
var ErrHierarchyAnchorGone = errors.New("hierarchy anchor is no longer visible")

// The hierarchy names its own page maximum like the other lists: 500 rooms, a larger limit is a full page and a next_batch.
const hierarchyPageLimit = 500

// Hierarchy reads the root and the client's anchor once and places the anchor; app.CollectPage then takes rounds of the
// order from there, each keeping its own position, and next_batch is the last room served.
func (s *NativeHierarchyService) Hierarchy(ctx context.Context, q HierarchyQuery) (*HierarchyPage, error) {
	frame, err := s.Tree.HierarchyRoot(ctx, q.ActorID, q.RootID, q.After)
	if err != nil {
		return nil, fmt.Errorf("hierarchy %s: %w", q.RootID, err)
	}
	t := newHierarchyTree(frame, q.RootID, s.Tree.HierarchyBelow(q.ActorID))
	if !t.root.Readable {
		return nil, fmt.Errorf("hierarchy %s: %w", q.RootID, domain.ErrNotFound)
	}
	cur := &hierarchyCursor{root: q.After == nil, level: 1} // from the root, or after it
	if q.After != nil && *q.After != q.RootID {
		if cur, err = s.resume(ctx, t, q); err != nil {
			return nil, err
		}
	}
	rooms, more, err := CollectPage(ctx, hierarchyLimit(q.Limit), func(ctx context.Context, span int) (RoundRead[HierarchyRoom], error) {
		return s.round(ctx, t, q, cur, span)
	})
	if err != nil {
		return nil, err
	}
	page := &HierarchyPage{Rooms: rooms}
	if more {
		next := rooms[len(rooms)-1].Node.ID
		page.Next = &next
	}
	return page, nil
}

// round serves, of the next span nodes of the order, those the fresh verdict and the projection still show.
func (s *NativeHierarchyService) round(ctx context.Context, t *hierarchyTree, q HierarchyQuery, cur *hierarchyCursor, span int) (RoundRead[HierarchyRoom], error) {
	page, err := s.order(ctx, t, q, cur, span)
	if err != nil || len(page) == 0 {
		return RoundRead[HierarchyRoom]{Done: true}, err
	}
	if err := s.children(ctx, t, page); err != nil {
		return RoundRead[HierarchyRoom]{}, err
	}
	fresh, err := s.freshVerdicts(ctx, q, page, t.full)
	if err != nil {
		return RoundRead[HierarchyRoom]{}, err
	}
	read := RoundRead[HierarchyRoom]{Read: len(page), Done: cur.done}
	// The membership verdict is fresher than the projection read and only narrows it: a root no longer readable
	// denies the whole page, a root left since is summarized alone, and rows and edges keep only rooms still
	// readable and joined.
	if m, ok := fresh[q.RootID]; !ok || !m.Readable {
		return RoundRead[HierarchyRoom]{}, fmt.Errorf("hierarchy %s: %w", q.RootID, domain.ErrNotFound)
	} else if !m.Joined {
		if q.After != nil {
			return RoundRead[HierarchyRoom]{}, ErrHierarchyAnchorGone
		}
		read.Done = true
		if page[0] == q.RootID {
			read.Rows, err = s.summarize(ctx, q, []HierarchyRoom{{JoinedCount: m.JoinedCount}}, []uuid.UUID{q.RootID})
		}
		return read, err
	}
	rooms, ids := servedHierarchyRows(page, t.full, fresh)
	read.Rows, err = s.summarize(ctx, q, rooms, ids)
	return read, err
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
func (s *NativeHierarchyService) summarize(ctx context.Context, q HierarchyQuery, rooms []HierarchyRoom, ids []uuid.UUID) ([]HierarchyRoom, error) {
	page := &HierarchyPage{Rooms: make([]HierarchyRoom, 0, len(rooms))}
	if len(ids) == 0 {
		return page.Rooms, nil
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
	return page.Rooms, s.annotateWorldReadable(ctx, page)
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

// hierarchyCursor is the request's own position in the breadth-first order, after the last node a round took, served
// or not. It never leaves the request and is never checked as a client's anchor: only the anchor the client sent is
// (resume).
type hierarchyCursor struct {
	root  bool           // the root comes first
	level int            // the level read (the root's children are level 1)
	from  int            // the position, on the level above, of the parent read
	after *HierarchyNode // the key within that parent after which the next child comes; Owner is from
	done  bool           // the order has ended
}

// order takes the next limit nodes of the breadth-first order below the root from the cursor and moves it past them,
// level by level: a level's parents are the visible spaces of the level above. suggested_only yields the root alone
// because no child is declared suggested.
func (s *NativeHierarchyService) order(ctx context.Context, t *hierarchyTree, q HierarchyQuery, cur *hierarchyCursor, limit int) ([]uuid.UUID, error) {
	var page []uuid.UUID
	if cur.root {
		page, cur.root = append(page, q.RootID), false
	}
	cur.done = cur.done || q.SuggestedOnly || t.levels == nil
	for len(page) < limit && !cur.done {
		if q.MaxDepth >= 0 && cur.level > q.MaxDepth {
			cur.done = true
			break
		}
		parents, err := s.levelAt(ctx, t, cur.level-1)
		if err != nil {
			return nil, err
		}
		if len(parents) == 0 {
			cur.done = true
			break
		}
		got, last, err := s.levelChildren(ctx, t, parents, cur, page, limit-len(page))
		if err != nil {
			return nil, err
		}
		if page = append(page, got...); len(page) < limit {
			cur.level, cur.from, cur.after = cur.level+1, 0, nil
		} else {
			cur.from, cur.after = last.Owner, last
		}
	}
	return page, nil
}

// levelChildren takes the next need children of parents from the cursor and the key of the last one. When every one of
// those parents is on this page, its children_state needs all its children anyway, so they are read once in full and
// taken from there.
func (s *NativeHierarchyService) levelChildren(ctx context.Context, t *hierarchyTree, parents []uuid.UUID, cur *hierarchyCursor,
	page []uuid.UUID, need int,
) ([]uuid.UUID, *HierarchyNode, error) {
	if cur.after != nil || slices.ContainsFunc(parents[cur.from:], func(p uuid.UUID) bool { return !slices.Contains(page, p) }) {
		return s.levelPage(ctx, t, parents, cur.from, cur.after, need)
	}
	if err := s.readChildren(ctx, t, parents[cur.from:]); err != nil {
		return nil, nil, err
	}
	var out []uuid.UUID
	var last HierarchyNode
	for i, parent := range parents[cur.from:] {
		kids := t.full[parent][:min(len(t.full[parent]), need-len(out))]
		if len(kids) > 0 {
			last = t.nodes[kids[len(kids)-1]]
			last.Owner = cur.from + i
		}
		out = append(out, kids...)
	}
	return out, &last, nil
}

// levelPage takes the next visible children of parents[from:] in order after the key, at most need of them, and the
// key of the last one. The parents are read a batch at a time, each batch twice as long as the one before, so the page
// reads the spaces and rooms of the parents it reaches and of none after them; the store reads a batch's rooms in its
// own rounds.
func (s *NativeHierarchyService) levelPage(ctx context.Context, t *hierarchyTree, parents []uuid.UUID, from int, after *HierarchyNode,
	need int,
) ([]uuid.UUID, *HierarchyNode, error) {
	if err := s.expand(ctx, t, parents[from:from+1]); err != nil {
		return nil, nil, err
	}
	m := newChildMerge(t, parents, from, after, need)
	for lo, hi := from, from+1; lo < len(parents); lo, hi = hi, min(len(parents), hi+2*(hi-lo)) {
		if err := s.expand(ctx, t, parents[lo:hi]); err != nil {
			return nil, nil, err
		}
		rooms, err := t.below.Rooms(ctx, HierarchyRoomsQuery{Parents: parents[lo:hi], First: lo, After: after, Limit: need - len(m.out)})
		if err != nil {
			return nil, nil, fmt.Errorf("hierarchy rooms: %w", err)
		}
		for _, room := range rooms {
			if m.room(room) {
				return m.out, &m.last, nil
			}
		}
		if m.finish(hi) {
			return m.out, &m.last, nil
		}
	}
	return m.out, &m.last, nil
}

// children completes t.full with every visible child of each space on the page, for its children_state.
func (s *NativeHierarchyService) children(ctx context.Context, t *hierarchyTree, page []uuid.UUID) error {
	spaces := slices.DeleteFunc(slices.Clone(page), func(id uuid.UUID) bool { return !t.nodes[id].IsSpace })
	return s.readChildren(ctx, t, spaces)
}

// readChildren reads, in one statement, the complete visible child lists of the spaces not read yet.
func (s *NativeHierarchyService) readChildren(ctx context.Context, t *hierarchyTree, spaces []uuid.UUID) error {
	spaces = slices.DeleteFunc(slices.Clone(spaces), func(id uuid.UUID) bool { _, read := t.full[id]; return read })
	if len(spaces) == 0 {
		return nil
	}
	if err := s.expand(ctx, t, spaces); err != nil {
		return err
	}
	rooms, err := t.below.Rooms(ctx, HierarchyRoomsQuery{Parents: spaces})
	if err != nil {
		return fmt.Errorf("hierarchy children: %w", err)
	}
	m := newChildMerge(t, spaces, 0, nil, math.MaxInt)
	for _, room := range rooms {
		m.room(room)
	}
	m.finish(len(spaces))
	for _, id := range spaces {
		t.full[id] = nil
	}
	for i, id := range m.out {
		t.full[spaces[m.owners[i]]] = append(t.full[spaces[m.owners[i]]], id)
	}
	return nil
}

// expand reads the visible child spaces of the visible spaces not read yet.
func (s *NativeHierarchyService) expand(ctx context.Context, t *hierarchyTree, spaces []uuid.UUID) error {
	spaces = slices.DeleteFunc(slices.Clone(spaces), func(id uuid.UUID) bool { _, read := t.kids[id]; return read })
	if len(spaces) == 0 {
		return nil
	}
	found, err := t.below.Spaces(ctx, spaces)
	if err != nil {
		return fmt.Errorf("hierarchy spaces: %w", err)
	}
	for _, id := range spaces {
		t.kids[id] = nil
	}
	for _, n := range found {
		t.nodes[n.ID], t.kids[n.SpaceParent] = n, append(t.kids[n.SpaceParent], n)
	}
	for _, id := range spaces {
		slices.SortFunc(t.kids[id], compareHierarchyKey)
	}
	return nil
}

// levelAt returns the visible spaces of level i (the root's is 0), reading every level above it first; nil when a level
// above it is empty.
func (s *NativeHierarchyService) levelAt(ctx context.Context, t *hierarchyTree, i int) ([]uuid.UUID, error) {
	for len(t.levels) <= i {
		last := t.levels[len(t.levels)-1]
		if len(last) == 0 {
			return nil, nil
		}
		if err := s.expand(ctx, t, last); err != nil {
			return nil, err
		}
		next := []uuid.UUID{}
		for _, id := range last {
			for _, kid := range t.kids[id] {
				t.level[kid.ID] = len(t.levels)
				next = append(next, kid.ID)
			}
		}
		t.levels = append(t.levels, next)
	}
	return t.levels[i], nil
}

// resume places the client's anchor below the root in the current order, once per request: the level it is on, its
// parent's position there and the key within that parent, reading the levels down to the anchor's parent. An anchor that
// is not a visible node of this hierarchy, or lies below max_depth, restarts pagination; no other node is ever checked
// this way.
func (s *NativeHierarchyService) resume(ctx context.Context, t *hierarchyTree, q HierarchyQuery) (*hierarchyCursor, error) {
	if q.SuggestedOnly || t.levels == nil {
		return nil, ErrHierarchyAnchorGone // the root alone is served
	}
	a := t.anchor // the root read returns the requested anchor alone
	if a == nil || !a.Projected || !a.Visible() {
		return nil, ErrHierarchyAnchorGone
	}
	placed := a.SpaceParent // a room is read below its space; a space must itself be read
	if a.IsSpace {
		placed = a.ID
	}
	for i := 1; ; i++ {
		if _, ok := t.level[placed]; ok {
			break
		}
		if spaces, err := s.levelAt(ctx, t, i); err != nil {
			return nil, err
		} else if spaces == nil {
			return nil, ErrHierarchyAnchorGone
		}
	}
	anchor := *a
	if a.IsSpace {
		anchor = t.nodes[a.ID]
	}
	level := t.level[anchor.SpaceParent] + 1
	if q.MaxDepth >= 0 && level > q.MaxDepth {
		return nil, ErrHierarchyAnchorGone
	}
	anchor.Owner = slices.Index(t.levels[level-1], anchor.SpaceParent)
	return &hierarchyCursor{level: level, from: anchor.Owner, after: &anchor}, nil
}

// hierarchyTree is the part of the root's collapsed projection read so far: each visible space hangs under the nearest
// visible space above it.
type hierarchyTree struct {
	below  HierarchyBelow
	root   HierarchyNode
	anchor *HierarchyNode
	nodes  map[uuid.UUID]HierarchyNode   // the root and the spaces and rooms read below it
	kids   map[uuid.UUID][]HierarchyNode // an expanded visible space: its visible child spaces in collapsed order
	levels [][]uuid.UUID                 // the visible spaces by depth as far as read; nil when nothing hangs below
	level  map[uuid.UUID]int             // a visible space on a level read: its depth
	full   map[uuid.UUID][]uuid.UUID     // a space whose children were read in full: its visible children
}

func newHierarchyTree(frame []HierarchyNode, root uuid.UUID, below HierarchyBelow) *hierarchyTree {
	t := &hierarchyTree{below: below, nodes: map[uuid.UUID]HierarchyNode{}, kids: map[uuid.UUID][]HierarchyNode{},
		level: map[uuid.UUID]int{}, full: map[uuid.UUID][]uuid.UUID{}}
	for _, n := range frame {
		if n.ID == root {
			t.root = n
		} else {
			anchor := n
			t.anchor = &anchor
		}
	}
	if t.root.Visible() && t.root.IsSpace {
		t.nodes[root], t.level[root], t.levels = t.root, 0, [][]uuid.UUID{{root}}
	}
	return t
}

func compareHierarchyKey(a, b HierarchyNode) int {
	return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), bytes.Compare(a.ID[:], b.ID[:]))
}

// childMerge interleaves, per parent, its visible child spaces with its visible rooms as they are read, in collapsed
// order (created_at, id), from the key on, until need children are taken.
type childMerge struct {
	t       *hierarchyTree
	parents []uuid.UUID
	parent  int // the parent being served
	space   int // its next child space
	need    int
	out     []uuid.UUID
	owners  []int         // the parent position of each child taken
	last    HierarchyNode // the key of the last child taken; Owner is its parent's position
}

func newChildMerge(t *hierarchyTree, parents []uuid.UUID, from int, after *HierarchyNode, need int) *childMerge {
	m := &childMerge{t: t, parents: parents, parent: from, need: need}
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

// room takes the child spaces before the room and then the room; it reports a full page.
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
	m.t.nodes[room.ID] = room
	m.take(room)
	return len(m.out) >= m.need
}

// finish takes the child spaces left after the last room, for this parent and every later one before end; it reports
// a full page.
func (m *childMerge) finish(end int) bool {
	for ; m.parent < end; m.parent, m.space = m.parent+1, 0 {
		if m.spaces(nil) {
			return true
		}
	}
	return false
}

// spaces takes the current parent's child spaces ordered before bound (all of them when bound is nil).
func (m *childMerge) spaces(bound *HierarchyNode) bool {
	kids := m.t.kids[m.parents[m.parent]]
	for ; m.space < len(kids) && (bound == nil || compareHierarchyKey(kids[m.space], *bound) < 0); m.space++ {
		if len(m.out) >= m.need {
			return true
		}
		m.take(kids[m.space])
	}
	return len(m.out) >= m.need
}

func (m *childMerge) take(n HierarchyNode) {
	m.last = n
	m.last.Owner = m.parent
	m.out, m.owners = append(m.out, n.ID), append(m.owners, m.parent)
}

// Visible is the projection's test for a hierarchy node: readable and joined.
func (n HierarchyNode) Visible() bool { return n.Readable && n.Joined }
