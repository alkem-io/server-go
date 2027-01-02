package app

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// RoomContextRequest reads one event of a room and up to Limit events around it (Matrix /event and /context).
type RoomContextRequest struct {
	Actor uuid.UUID
	Room  uuid.UUID
	Event uuid.UUID
	Limit int
}

// NeighborLimits splits the client's one limit, served as at most contextLimit events, between the two sides.
func (r RoomContextRequest) NeighborLimits() (before, after int) {
	limit := min(max(r.Limit, 0), contextLimit)
	return limit / 2, limit - limit/2
}

// RoomContextPage is the event, the events before it (newest first) and after it (oldest first), the cursors that
// continue each way from the page edges, and the senders' current membership and faces.
type RoomContextPage struct {
	Event         MessageView
	Before, After []MessageView
	Start, End    string
	Members       RoomMembership
	Profiles      map[uuid.UUID]SyncProfile
}

// RoomContext reads through the one history implementation under its fresh READ gate; an event of another room or
// one absent from a readable room is not found; an unreadable room is forbidden.
func (s *NativeSyncService) RoomContext(ctx context.Context, req RoomContextRequest) (RoomContextPage, error) {
	return inSnapshot(ctx, s, func(ctx context.Context, r *reading) (RoomContextPage, error) { return r.roomContext(ctx, req) })
}

func (s *reading) roomContext(ctx context.Context, req RoomContextRequest) (RoomContextPage, error) {
	doc, err := s.Messages.ReadMessages(ctx, MessageReadQuery{ActorID: req.Actor, ScopeID: req.Room, MessageID: &req.Event,
		Mode: MessageReadTimeline, First: 1})
	if err != nil {
		return RoomContextPage{}, fmt.Errorf("room event: %w", err)
	}
	if len(doc.Page.Edges) == 0 {
		return RoomContextPage{}, domain.ErrNotFound
	}
	at := doc.Page.Edges[0]
	page := RoomContextPage{Event: at.Node, Start: at.Cursor, End: at.Cursor}
	before, after := req.NeighborLimits()
	if before > 0 {
		if page.Before, page.Start, err = s.around(ctx, req, MessageReadQuery{Last: before, Before: at.Cursor}, page.Start); err != nil {
			return RoomContextPage{}, err
		}
		slices.Reverse(page.Before)
	}
	if after > 0 {
		if page.After, page.End, err = s.around(ctx, req, MessageReadQuery{First: after, After: at.Cursor}, page.End); err != nil {
			return RoomContextPage{}, err
		}
	}
	events := append(append([]MessageView{page.Event}, page.Before...), page.After...)
	ms, err := s.Membership.Memberships(ctx, RoomMembershipQuery{ActorID: req.Actor, RoomIDs: []uuid.UUID{req.Room},
		Lazy: true, TimelineSenders: map[uuid.UUID][]uuid.UUID{req.Room: timelineSenders(events)}})
	if err != nil {
		return RoomContextPage{}, fmt.Errorf("room context members: %w", err)
	}
	members := map[uuid.UUID]RoomMembership{}
	for _, m := range ms {
		members[m.RoomID], page.Members = m, m
	}
	if page.Profiles, err = s.Profiles.Profiles(ctx, req.Actor, memberActors(members)); err != nil {
		return RoomContextPage{}, fmt.Errorf("room context profiles: %w", err)
	}
	return page, nil
}

// around reads one side of the event, in time order, and the cursor at its far edge (edge when the side is empty).
func (s *reading) around(ctx context.Context, req RoomContextRequest, q MessageReadQuery, edge string) ([]MessageView, string, error) {
	q.ActorID, q.ScopeID, q.Mode = req.Actor, req.Room, MessageReadTimeline
	doc, err := s.Messages.ReadMessages(ctx, q)
	if err != nil {
		return nil, "", fmt.Errorf("room context: %w", err)
	}
	out := make([]MessageView, 0, len(doc.Page.Edges))
	for _, e := range doc.Page.Edges {
		out = append(out, e.Node)
	}
	if n := len(doc.Page.Edges); n > 0 {
		if q.Last > 0 {
			edge = doc.Page.Edges[0].Cursor
		} else {
			edge = doc.Page.Edges[n-1].Cursor
		}
	}
	return out, edge, nil
}
