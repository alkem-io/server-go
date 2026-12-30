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

// HierarchyTreeRepository reads the hierarchy's root and anchor, the Matrix spaces directly below given spaces (the
// nearest space above each is its SpaceParent) and the rooms of a page; each read asks READ for the rows it returns only.
type HierarchyTreeRepository interface {
	HierarchyRoot(ctx context.Context, actor, root uuid.UUID, anchor *uuid.UUID) ([]HierarchyNode, error)
	HierarchySpaces(ctx context.Context, actor uuid.UUID, parents []uuid.UUID) ([]HierarchyNode, error)
	HierarchyRooms(ctx context.Context, query HierarchyRoomsQuery) (HierarchyRoomSpan, error)
}

// HierarchyRoomSpan is one span of a room read: the rooms the reader sees, in order, how many rooms the span read, and
// its last room, seen or not, after which the next span starts.
type HierarchyRoomSpan struct {
	Rooms []HierarchyNode
	Read  int
	Last  *HierarchyNode
}

// keys lists the span's rooms in order for the merge: the rooms seen, then the last one when it is not seen, which only
// moves the merge past it.
func (s HierarchyRoomSpan) keys() []HierarchyNode {
	if s.Last != nil && !s.Last.Visible() {
		return append(slices.Clone(s.Rooms), *s.Last)
	}
	return s.Rooms
}

// ErrHierarchyAnchorGone restarts pagination: the anchor is no longer in the caller's current hierarchy.
var ErrHierarchyAnchorGone = errors.New("hierarchy anchor is no longer visible")

// The hierarchy names its own page maximum like the other lists: 500 rooms, a larger limit is a full page and a next_batch.
const hierarchyPageLimit = 500

func (s *NativeHierarchyService) Hierarchy(ctx context.Context, q HierarchyQuery) (*HierarchyPage, error) {
	at, first := q.After, true
	rooms, more, err := CollectPage(ctx, hierarchyLimit(q.Limit), func(ctx context.Context, span int) (RoundRead[HierarchyRoom], error) {
		read, last, err := s.round(ctx, q, at, first, span)
		at, first = last, false
		return read, err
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

// round serves the next span nodes of the order after at that the fresh verdict and the projection still show, and
// returns the last node it read, served or not, which only the next round continues from.
func (s *NativeHierarchyService) round(ctx context.Context, q HierarchyQuery, at *uuid.UUID, first bool, span int) (RoundRead[HierarchyRoom], *uuid.UUID, error) {
	frame, err := s.Tree.HierarchyRoot(ctx, q.ActorID, q.RootID, at)
	if err != nil {
		return RoundRead[HierarchyRoom]{}, nil, fmt.Errorf("hierarchy %s: %w", q.RootID, err)
	}
	t := newHierarchyTree(frame, q.RootID)
	if !t.root.Readable {
		return RoundRead[HierarchyRoom]{}, nil, fmt.Errorf("hierarchy %s: %w", q.RootID, domain.ErrNotFound)
	}
	page, more, err := s.order(ctx, t, q, at, span)
	if err != nil || len(page) == 0 {
		return RoundRead[HierarchyRoom]{Done: true}, nil, err
	}
	if err := s.children(ctx, t, q.ActorID, page); err != nil {
		return RoundRead[HierarchyRoom]{}, nil, err
	}
	childIDs := t.full
	fresh, err := s.freshVerdicts(ctx, q, page, childIDs)
	if err != nil {
		return RoundRead[HierarchyRoom]{}, nil, err
	}
	// The membership verdict is fresher than the projection read and only narrows it: a root no longer readable
	// denies the whole page, a root left since is summarized alone, and rows and edges keep only rooms still
	// readable and joined.
	if m, ok := fresh[q.RootID]; !ok || !m.Readable {
		return RoundRead[HierarchyRoom]{}, nil, fmt.Errorf("hierarchy %s: %w", q.RootID, domain.ErrNotFound)
	} else if !m.Joined {
		if q.After != nil {
			return RoundRead[HierarchyRoom]{}, nil, ErrHierarchyAnchorGone
		}
		var rooms []HierarchyRoom
		if first {
			rooms, err = s.summarize(ctx, q, []HierarchyRoom{{JoinedCount: m.JoinedCount}}, []uuid.UUID{q.RootID})
		}
		return RoundRead[HierarchyRoom]{Rows: rooms, Read: len(page), Done: true}, nil, err
	}
	rooms, ids := servedHierarchyRows(page, childIDs, fresh)
	served, err := s.summarize(ctx, q, rooms, ids)
	return RoundRead[HierarchyRoom]{Rows: served, Read: len(page), Done: !more}, &page[len(page)-1], err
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

// hierarchyPage cuts the next limit nodes after the anchor; more reports nodes beyond them.
func hierarchyPage(order []uuid.UUID, after *uuid.UUID, limit int) ([]uuid.UUID, bool, error) {
	start := 0
	if after != nil {
		i := slices.Index(order, *after)
		if i < 0 {
			return nil, false, ErrHierarchyAnchorGone
		}
		start = i + 1
	}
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

// order is the next limit nodes of the breadth-first order below the root after the anchor, read level by level: a
// level's parents are the visible spaces of the level above, its rooms are read from the anchor on, a round's worth at a
// time. A READ-but-left root is summarized alone, and suggested_only yields the root alone because no child is declared
// suggested.
func (s *NativeHierarchyService) order(ctx context.Context, t *hierarchyTree, q HierarchyQuery, at *uuid.UUID, limit int) ([]uuid.UUID, bool, error) {
	if q.SuggestedOnly || t.levels == nil {
		return hierarchyPage([]uuid.UUID{q.RootID}, at, limit)
	}
	level, from, after, err := s.resume(ctx, t, q, at)
	if err != nil {
		return nil, false, err
	}
	var page []uuid.UUID
	if at == nil {
		page = append(page, q.RootID)
	}
	for ; len(page) <= limit && (q.MaxDepth < 0 || level <= q.MaxDepth); level++ {
		parents, err := s.levelAt(ctx, t, q.ActorID, level-1)
		if err != nil {
			return nil, false, err
		}
		if len(parents) == 0 {
			break
		}
		got, err := s.levelChildren(ctx, t, q.ActorID, parents, from, after, page, limit+1-len(page))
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

// levelPage serves the next visible children of parents[from:] in order, at most need of them. The parents are read a
// batch at a time, each batch twice as long as the one before, so the page reads the spaces and rooms of the parents it
// reaches and of none after them. A batch's rooms are read a span at a time from the keyset; a span holding rooms the
// reader cannot see is followed by one twice as long.
func (s *NativeHierarchyService) levelPage(ctx context.Context, t *hierarchyTree, actor uuid.UUID, parents []uuid.UUID,
	from int, after *HierarchyNode, need int,
) ([]uuid.UUID, error) {
	if err := s.expand(ctx, t, actor, parents[from:from+1]); err != nil {
		return nil, err
	}
	m := newChildMerge(t, parents, from, after, need)
	for lo, hi := from, from+1; lo < len(parents); lo, hi = hi, min(len(parents), hi+2*(hi-lo)) {
		if err := s.expand(ctx, t, actor, parents[lo:hi]); err != nil {
			return nil, err
		}
		groups, owners := t.groupsOf(parents[lo:hi], lo)
		for span := need - len(m.out); ; span *= 2 {
			rooms, err := s.Tree.HierarchyRooms(ctx, HierarchyRoomsQuery{ActorID: actor, Groups: groups, Owners: owners, After: m.last, Limit: span})
			if err != nil {
				return nil, fmt.Errorf("hierarchy rooms: %w", err)
			}
			for _, room := range rooms.keys() {
				if m.room(room) {
					return m.out, nil
				}
			}
			if rooms.Read < span {
				break
			}
		}
		if m.finish(hi) {
			return m.out, nil
		}
	}
	return m.out, nil
}

// children completes t.full with every visible child of each space on the page, for its children_state.
func (s *NativeHierarchyService) children(ctx context.Context, t *hierarchyTree, actor uuid.UUID, page []uuid.UUID) error {
	spaces := slices.DeleteFunc(slices.Clone(page), func(id uuid.UUID) bool { return !t.nodes[id].IsSpace })
	return s.readChildren(ctx, t, actor, spaces)
}

// readChildren reads, in one statement, the complete visible child lists of the spaces not read yet.
func (s *NativeHierarchyService) readChildren(ctx context.Context, t *hierarchyTree, actor uuid.UUID, spaces []uuid.UUID) error {
	spaces = slices.DeleteFunc(slices.Clone(spaces), func(id uuid.UUID) bool { _, read := t.full[id]; return read })
	if len(spaces) == 0 {
		return nil
	}
	if err := s.expand(ctx, t, actor, spaces); err != nil {
		return err
	}
	groups, owners := t.groupsOf(spaces, 0)
	rooms, err := s.Tree.HierarchyRooms(ctx, HierarchyRoomsQuery{ActorID: actor, Groups: groups, Owners: owners})
	if err != nil {
		return fmt.Errorf("hierarchy children: %w", err)
	}
	m := newChildMerge(t, spaces, 0, nil, math.MaxInt)
	for _, room := range rooms.keys() {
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

// expand reads, for the visible spaces not read yet, their visible child spaces and the hidden spaces that collapse into
// them: the spaces directly below each, then below each hidden one found, until no hidden space is left.
func (s *NativeHierarchyService) expand(ctx context.Context, t *hierarchyTree, actor uuid.UUID, spaces []uuid.UUID) error {
	var frontier []uuid.UUID
	for _, id := range spaces {
		if _, read := t.groups[id]; !read {
			t.groups[id] = []uuid.UUID{id}
			frontier = append(frontier, id)
		}
	}
	expanded := slices.Clone(frontier)
	for len(frontier) > 0 {
		found, err := s.Tree.HierarchySpaces(ctx, actor, frontier)
		if err != nil {
			return fmt.Errorf("hierarchy spaces: %w", err)
		}
		frontier = nil
		for _, n := range found {
			owner := t.owner[n.SpaceParent]
			t.nodes[n.ID] = n
			if n.Visible() {
				t.owner[n.ID] = n.ID
				t.kids[owner] = append(t.kids[owner], n)
			} else {
				t.owner[n.ID] = owner
				t.groups[owner] = append(t.groups[owner], n.ID)
				frontier = append(frontier, n.ID)
			}
		}
	}
	for _, id := range expanded {
		slices.SortFunc(t.kids[id], compareHierarchyKey)
	}
	return nil
}

// levelAt returns the visible spaces of level i (the root's is 0), reading every level above it first; nil when a level
// above it is empty.
func (s *NativeHierarchyService) levelAt(ctx context.Context, t *hierarchyTree, actor uuid.UUID, i int) ([]uuid.UUID, error) {
	for len(t.levels) <= i {
		last := t.levels[len(t.levels)-1]
		if len(last) == 0 {
			return nil, nil
		}
		if err := s.expand(ctx, t, actor, last); err != nil {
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

// resume locates the anchor in the current order: the level it is on, its parent's position there and the keyset
// within that parent, reading the levels down to the anchor's parent. An anchor that is not a visible node of this
// hierarchy, or lies below max_depth, restarts pagination.
func (s *NativeHierarchyService) resume(ctx context.Context, t *hierarchyTree, q HierarchyQuery, at *uuid.UUID) (int, int, *HierarchyNode, error) {
	if at == nil || *at == t.root.ID {
		return 1, 0, nil, nil
	}
	a := t.anchor // the root read returns the requested anchor alone
	if a == nil || !a.Projected || !a.Visible() {
		return 0, 0, nil, ErrHierarchyAnchorGone
	}
	placed := a.SpaceParent // a room is read below its space; a space must itself be read
	if a.IsSpace {
		placed = a.ID
	}
	for i := 1; ; i++ {
		if _, ok := t.owner[placed]; ok {
			break
		}
		if spaces, err := s.levelAt(ctx, t, q.ActorID, i); err != nil {
			return 0, 0, nil, err
		} else if spaces == nil {
			return 0, 0, nil, ErrHierarchyAnchorGone
		}
	}
	anchor, parent := *a, t.owner[a.SpaceParent]
	if a.IsSpace {
		if t.owner[a.ID] != a.ID {
			return 0, 0, nil, ErrHierarchyAnchorGone
		}
		anchor = t.nodes[a.ID]
	}
	level := t.level[parent] + 1
	if q.MaxDepth >= 0 && level > q.MaxDepth {
		return 0, 0, nil, ErrHierarchyAnchorGone
	}
	anchor.Owner = slices.Index(t.levels[level-1], parent)
	return level, anchor.Owner, &anchor, nil
}

// hierarchyTree is the part of the root's collapsed projection read so far: each visible space hangs under the nearest
// visible space above it, and the rooms below a hidden space belong to that same visible space.
type hierarchyTree struct {
	root   HierarchyNode
	anchor *HierarchyNode
	nodes  map[uuid.UUID]HierarchyNode   // the root and the spaces read below it
	owner  map[uuid.UUID]uuid.UUID       // a space read: the visible space its rooms belong to
	kids   map[uuid.UUID][]HierarchyNode // an expanded visible space: its visible child spaces in collapsed order
	groups map[uuid.UUID][]uuid.UUID     // an expanded visible space: itself and the hidden spaces that collapse into it
	levels [][]uuid.UUID                 // the visible spaces by depth as far as read; nil when nothing hangs below
	level  map[uuid.UUID]int             // a visible space on a level read: its depth
	full   map[uuid.UUID][]uuid.UUID     // a space whose children were read in full: its visible children
}

func newHierarchyTree(frame []HierarchyNode, root uuid.UUID) *hierarchyTree {
	t := &hierarchyTree{nodes: map[uuid.UUID]HierarchyNode{}, owner: map[uuid.UUID]uuid.UUID{}, kids: map[uuid.UUID][]HierarchyNode{},
		groups: map[uuid.UUID][]uuid.UUID{}, level: map[uuid.UUID]int{}, full: map[uuid.UUID][]uuid.UUID{}}
	for _, n := range frame {
		if n.ID == root {
			t.root = n
		} else {
			anchor := n
			t.anchor = &anchor
		}
	}
	if t.root.Visible() && t.root.IsSpace {
		t.nodes[root], t.owner[root], t.level[root], t.levels = t.root, root, 0, [][]uuid.UUID{{root}}
	}
	return t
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

// finish serves the child spaces left after the last room, for this parent and every later one before end; it reports
// a full page.
func (m *childMerge) finish(end int) bool {
	for ; m.parent < end; m.parent, m.space = m.parent+1, 0 {
		if m.spaces(nil) {
			return true
		}
	}
	return false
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
