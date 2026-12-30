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
	if len(rooms) == 0 {
		return page, nil
	}
	if !cur.alone {
		if err := s.edges(ctx, t, q, rooms); err != nil {
			return nil, err
		}
	}
	if more {
		next := rooms[len(rooms)-1].Node.ID
		page.Next = &next
	}
	return page, s.annotateWorldReadable(ctx, page)
}

// round admits, of the next span nodes of the order, those the fresh verdict and the projection still show: everything
// that decides whether a node is served is decided here, so CollectPage's own refill takes the next node after a drop.
func (s *NativeHierarchyService) round(ctx context.Context, t *hierarchyTree, q HierarchyQuery, cur *hierarchyCursor, span int) (RoundRead[HierarchyRoom], error) {
	page, err := s.order(ctx, t, q, cur, span)
	if err != nil || len(page) == 0 {
		return RoundRead[HierarchyRoom]{Done: true}, err
	}
	fresh, err := s.memberships(ctx, t, q, append([]uuid.UUID{q.RootID}, page...))
	if err != nil {
		return RoundRead[HierarchyRoom]{}, err
	}
	read := RoundRead[HierarchyRoom]{Read: len(page), Done: cur.done}
	// The membership verdict is fresher than the projection read and only narrows it: a root no longer readable
	// denies the whole page, a root left since is served alone, and a node is served only while it is readable and
	// joined.
	if m := fresh[q.RootID]; !m.Readable {
		return RoundRead[HierarchyRoom]{}, fmt.Errorf("hierarchy %s: %w", q.RootID, domain.ErrNotFound)
	} else if !m.Joined {
		if q.After != nil {
			return RoundRead[HierarchyRoom]{}, ErrHierarchyAnchorGone
		}
		read.Done = true
		if cur.alone = page[0] == q.RootID; cur.alone {
			read.Rows, err = s.summarize(ctx, q, []HierarchyRoom{{JoinedCount: m.JoinedCount}}, []uuid.UUID{q.RootID})
		}
		return read, err
	}
	var rooms []HierarchyRoom
	var ids []uuid.UUID
	for _, id := range page {
		if m := fresh[id]; m.Readable && m.Joined {
			rooms, ids = append(rooms, HierarchyRoom{JoinedCount: m.JoinedCount}), append(ids, id)
		}
	}
	read.Rows, err = s.summarize(ctx, q, rooms, ids)
	return read, err
}

// edges completes the children_state of the served spaces, once per page: each one's full visible child list, read in
// one statement for the spaces not read yet, kept to the children the fresh verdict still shows readable and joined.
func (s *NativeHierarchyService) edges(ctx context.Context, t *hierarchyTree, q HierarchyQuery, rooms []HierarchyRoom) error {
	var spaces, kids []uuid.UUID
	for _, room := range rooms {
		if t.nodes[room.Node.ID].IsSpace {
			spaces = append(spaces, room.Node.ID)
		}
	}
	if err := s.readChildren(ctx, t, spaces); err != nil {
		return err
	}
	for _, id := range spaces {
		kids = append(kids, t.full[id]...)
	}
	fresh, err := s.memberships(ctx, t, q, kids)
	if err != nil {
		return err
	}
	for i := range rooms {
		rooms[i].Children = slices.DeleteFunc(slices.Clone(t.full[rooms[i].Node.ID]), func(c uuid.UUID) bool {
			return !fresh[c].Readable || !fresh[c].Joined
		})
	}
	return nil
}

// summarize completes the admitted rows from the canonical projection (name, topic, avatar, creation); a row the
// projection no longer returns readable is dropped.
func (s *NativeHierarchyService) summarize(ctx context.Context, q HierarchyQuery, rooms []HierarchyRoom, ids []uuid.UUID) ([]HierarchyRoom, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	nodes, err := s.Projection.ProjectedNodes(ctx, ProjectionQuery{ActorID: q.ActorID, IDs: ids})
	if err != nil {
		return nil, fmt.Errorf("hierarchy %s: %w", q.RootID, err)
	}
	byID := make(map[uuid.UUID]ProjectedNode, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	served := make([]HierarchyRoom, 0, len(rooms))
	for i, id := range ids {
		if n, ok := byID[id]; ok && n.Readable {
			rooms[i].Node, rooms[i].IsSpace = n, n.IsSpace
			served = append(served, rooms[i])
		}
	}
	return served, nil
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

// memberships asks membership once for the ids not asked yet in this request and returns every verdict read so far; an
// id the read does not return is neither readable nor joined.
func (s *NativeHierarchyService) memberships(ctx context.Context, t *hierarchyTree, q HierarchyQuery, ids []uuid.UUID) (map[uuid.UUID]RoomMembership, error) {
	var ask []uuid.UUID
	for _, id := range ids {
		if _, asked := t.fresh[id]; !asked {
			t.fresh[id], ask = RoomMembership{RoomID: id}, append(ask, id)
		}
	}
	if len(ask) == 0 {
		return t.fresh, nil
	}
	memberships, err := s.Membership.Memberships(ctx, RoomMembershipQuery{ActorID: q.ActorID, RoomIDs: ask})
	if err != nil {
		return nil, fmt.Errorf("hierarchy %s: memberships: %w", q.RootID, err)
	}
	for _, m := range memberships {
		t.fresh[m.RoomID] = m
	}
	return t.fresh, nil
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
	alone bool           // the root was left since and is served alone, without children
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
	var out []HierarchyNode
	for lo, hi := from, from+1; lo < len(parents) && len(out) < need; lo, hi = hi, min(len(parents), hi+2*(hi-lo)) {
		if err := s.expand(ctx, t, parents[lo:hi]); err != nil {
			return nil, nil, err
		}
		rooms, err := t.below.Rooms(ctx, HierarchyRoomsQuery{Parents: parents[lo:hi], First: lo, After: after, Limit: need - len(out)})
		if err != nil {
			return nil, nil, fmt.Errorf("hierarchy rooms: %w", err)
		}
		out = append(out, t.merge(parents[lo:hi], lo, rooms, after, need-len(out))...)
	}
	if len(out) == 0 {
		return nil, nil, nil
	}
	ids := make([]uuid.UUID, len(out))
	for i, n := range out {
		ids[i] = n.ID
	}
	return ids, &out[len(out)-1], nil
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
	for _, id := range spaces {
		t.full[id] = nil
	}
	for _, n := range t.merge(spaces, 0, rooms, nil, math.MaxInt) {
		t.full[spaces[n.Owner]] = append(t.full[spaces[n.Owner]], n.ID)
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
	fresh  map[uuid.UUID]RoomMembership  // the membership verdicts read in this request
}

func newHierarchyTree(frame []HierarchyNode, root uuid.UUID, below HierarchyBelow) *hierarchyTree {
	t := &hierarchyTree{below: below, nodes: map[uuid.UUID]HierarchyNode{}, kids: map[uuid.UUID][]HierarchyNode{},
		level: map[uuid.UUID]int{}, full: map[uuid.UUID][]uuid.UUID{}, fresh: map[uuid.UUID]RoomMembership{}}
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

// merge orders the rooms read under parents (parents[i] at position first+i) with the parents' known child spaces, by
// parent position and then (created_at, id), after the key, and cuts the list to limit. The cut is exact because the
// store returns the first limit rooms after the key: a child space beyond the last of them is beyond limit children.
func (t *hierarchyTree) merge(parents []uuid.UUID, first int, rooms []HierarchyNode, after *HierarchyNode, limit int) []HierarchyNode {
	out := slices.Clone(rooms)
	for _, room := range rooms {
		t.nodes[room.ID] = room
	}
	for i, parent := range parents {
		for _, kid := range t.kids[parent] {
			if kid.Owner = first + i; after == nil || compareHierarchyOrder(kid, *after) > 0 {
				out = append(out, kid)
			}
		}
	}
	slices.SortFunc(out, compareHierarchyOrder)
	return out[:min(limit, len(out))]
}

func compareHierarchyOrder(a, b HierarchyNode) int {
	return cmp.Or(cmp.Compare(a.Owner, b.Owner), compareHierarchyKey(a, b))
}

// Visible is the projection's test for a hierarchy node: readable and joined.
func (n HierarchyNode) Visible() bool { return n.Readable && n.Joined }
