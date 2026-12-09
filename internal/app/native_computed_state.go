package app

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
)

// The one computed-room-state renderer: native sync and the hierarchy endpoint
// both consume RoomComputedState; nothing else derives these keys.

// NativeHierarchyRepository lists the projected entities below each root through entity_subtree, so a room's
// collapsed children are complete even when it is the only candidate (contract 4467c31 §4 E1).
type NativeHierarchyRepository interface {
	ProjectedDescendants(ctx context.Context, roots []uuid.UUID) (map[uuid.UUID][]uuid.UUID, error)
}

type NativeComputedStateService struct {
	Projection  NativeProjectionRepository
	Descendants NativeHierarchyRepository
}

// RoomComputedState is a room's current computed state, already sanitized by the canonical projection: forbidden
// metadata arrives as the subject alone with avatar/topic empty, so it is current state, not a clear. The Matrix
// adapter serializes it once for sync and hierarchy.
type RoomComputedState struct {
	IsSpace         bool
	Name            string
	AvatarLocatorID *uuid.UUID
	Topic           string
	ParentID        *uuid.UUID
	Children        []uuid.UUID
	OwningSpaceID   *uuid.UUID
	CreatedAt       time.Time
}

// RoomComputedState computes each readable room's complete current computed state for the caller: its own sanitized
// metadata, its collapsed wire parent and ALL its collapsed joined children (from the projected entities below it, not
// from the caller's candidate subset). Joining is not required: the anonymous viewer and a READ-but-left
// preview get the same state, and never a membership of their own from it. A room the caller cannot read has none.
func (s *NativeComputedStateService) RoomComputedState(ctx context.Context, actor uuid.UUID, rooms []uuid.UUID) (map[uuid.UUID]RoomComputedState, error) {
	below, err := s.Descendants.ProjectedDescendants(ctx, rooms)
	if err != nil {
		return nil, fmt.Errorf("computed state: descendants: %w", err)
	}
	ids := slices.Clone(rooms)
	for _, d := range below {
		ids = append(ids, d...)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	nodes, err := s.Projection.ProjectedNodes(ctx, ProjectionQuery{ActorID: actor, IDs: slices.Compact(ids)})
	if err != nil {
		return nil, fmt.Errorf("computed state: projection: %w", err)
	}
	return ProjectedRoomStates(nodes, rooms), nil
}

// ProjectedRoomStates builds current state when the caller's snapshot already includes the room graph.
func ProjectedRoomStates(nodes []ProjectedNode, rooms []uuid.UUID) map[uuid.UUID]RoomComputedState {
	byID, children := collapsedGraph(nodes)
	out := make(map[uuid.UUID]RoomComputedState, len(rooms))
	for _, id := range rooms {
		n, ok := byID[id]
		if !ok || !n.Readable {
			continue
		}
		st := RoomComputedState{IsSpace: n.IsSpace, Name: n.Name, Topic: n.Topic, ParentID: n.ProjectedParentID,
			OwningSpaceID: n.OwningSpaceID, CreatedAt: n.CreatedAt, Children: children[id]}
		if n.AvatarReadable {
			st.AvatarLocatorID = n.AvatarLocatorID
		}
		out[id] = st
	}
	return out
}

// collapsedGraph indexes projected nodes and lists each node's readable, joined collapsed children in creation order.
func collapsedGraph(nodes []ProjectedNode) (map[uuid.UUID]ProjectedNode, map[uuid.UUID][]uuid.UUID) {
	byID := make(map[uuid.UUID]ProjectedNode, len(nodes))
	kids := map[uuid.UUID][]ProjectedNode{}
	for _, n := range nodes {
		byID[n.ID] = n
		if n.Readable && n.Joined && n.ProjectedParentID != nil {
			kids[*n.ProjectedParentID] = append(kids[*n.ProjectedParentID], n)
		}
	}
	children := make(map[uuid.UUID][]uuid.UUID, len(kids))
	for parent, cs := range kids {
		slices.SortFunc(cs, func(a, b ProjectedNode) int {
			return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), bytes.Compare(a.ID[:], b.ID[:]))
		})
		for _, c := range cs {
			children[parent] = append(children[parent], c.ID)
		}
	}
	return byID, children
}
