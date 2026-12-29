package app

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// NativeHierarchyService answers GET /v1/rooms/{roomId}/hierarchy (package M6) over the collapsed projection of
// projection contract 4467c31 §2/§6: current READ on the root, breadth first over joined projected nodes in a
// deterministic order, summaries from the canonical sanitized projection. No hidden node, count or summary fills a gap.
type NativeHierarchyService struct {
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

// ErrHierarchyAnchorGone restarts pagination: the anchor is no longer in the caller's current hierarchy.
var ErrHierarchyAnchorGone = errors.New("hierarchy anchor is no longer visible")

// The hierarchy names its own page maximum like the other lists: 500 rooms, a larger limit is a full page and a next_batch.
const hierarchyPageLimit = 500

func (s *NativeHierarchyService) Hierarchy(ctx context.Context, q HierarchyQuery) (*HierarchyPage, error) {
	nodes, err := s.Projection.ProjectedNodes(ctx, ProjectionQuery{ActorID: q.ActorID, RootID: &q.RootID})
	if err != nil {
		return nil, fmt.Errorf("hierarchy %s: %w", q.RootID, err)
	}
	byID, childIDs := collapsedGraph(nodes)
	root, ok := byID[q.RootID]
	if !ok || !root.Readable {
		return nil, fmt.Errorf("hierarchy %s: %w", q.RootID, domain.ErrNotFound)
	}
	order := hierarchyOrder(root, childIDs, q)
	page, more, err := hierarchyPage(order, q)
	if err != nil {
		return nil, err
	}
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
		page := &HierarchyPage{Rooms: []HierarchyRoom{{Node: root, IsSpace: root.IsSpace, JoinedCount: m.JoinedCount}}}
		return page, s.annotateWorldReadable(ctx, page)
	}
	visible := func(id uuid.UUID) bool { m, ok := fresh[id]; return ok && m.Readable && m.Joined }
	out := &HierarchyPage{Rooms: make([]HierarchyRoom, 0, len(page))}
	for _, id := range page {
		if !visible(id) {
			continue
		}
		children := slices.DeleteFunc(slices.Clone(childIDs[id]), func(c uuid.UUID) bool { return !visible(c) })
		out.Rooms = append(out.Rooms, HierarchyRoom{Node: byID[id], IsSpace: byID[id].IsSpace, JoinedCount: fresh[id].JoinedCount, Children: children})
	}
	if more {
		next := page[len(page)-1]
		out.Next = &next
	}
	return out, s.annotateWorldReadable(ctx, out)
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
	limit := q.Limit
	if limit <= 0 || limit > hierarchyPageLimit {
		limit = hierarchyPageLimit
	}
	end := min(start+limit, len(order))
	return order[start:end], end < len(order), nil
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

// hierarchyOrder is the breadth-first room order below the root. A READ-but-left root is summarized alone, and
// suggested_only yields the root alone because no child is declared suggested.
func hierarchyOrder(root ProjectedNode, childIDs map[uuid.UUID][]uuid.UUID, q HierarchyQuery) []uuid.UUID {
	order := []uuid.UUID{root.ID}
	if q.SuggestedOnly || !root.Joined {
		return order
	}
	type item struct {
		id    uuid.UUID
		depth int
	}
	queue := []item{{root.ID, 0}}
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		if q.MaxDepth >= 0 && it.depth >= q.MaxDepth {
			continue
		}
		for _, c := range childIDs[it.id] {
			order = append(order, c)
			queue = append(queue, item{c, it.depth + 1})
		}
	}
	return order
}
