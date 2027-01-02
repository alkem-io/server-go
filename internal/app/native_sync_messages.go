package app

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
)

// RoomMessagesRequest pages one room's timeline from its scoped pagination cursor.
type RoomMessagesRequest struct {
	Actor   uuid.UUID
	Room    uuid.UUID
	Cursor  string
	Forward bool
	Limit   int
}

// RoomMessagesPage is a page in wire order (newest first backwards), the cursor to continue ("" at the end), the
// senders' current membership and the faces the viewer may see.
type RoomMessagesPage struct {
	Events   []MessageView
	Next     string
	Members  RoomMembership
	Profiles map[uuid.UUID]SyncProfile
}

// RoomMessages reads through M2's one history implementation under its fresh READ gate.
func (s *NativeSyncService) RoomMessages(ctx context.Context, req RoomMessagesRequest) (RoomMessagesPage, error) {
	return inSnapshot(ctx, s, func(ctx context.Context, r *reading) (RoomMessagesPage, error) { return r.roomMessages(ctx, req) })
}

func (s *reading) roomMessages(ctx context.Context, req RoomMessagesRequest) (RoomMessagesPage, error) {
	q := MessageReadQuery{ActorID: req.Actor, ScopeID: req.Room, Mode: MessageReadTimeline}
	events, next, err := s.historyPage(ctx, q, req.Cursor, req.Forward, req.Limit)
	if err != nil {
		return RoomMessagesPage{}, fmt.Errorf("room messages: %w", err)
	}
	page := RoomMessagesPage{Events: events, Next: next}
	ms, err := s.Membership.Memberships(ctx, RoomMembershipQuery{ActorID: req.Actor, RoomIDs: []uuid.UUID{req.Room},
		Lazy: true, TimelineSenders: map[uuid.UUID][]uuid.UUID{req.Room: timelineSenders(page.Events)}})
	if err != nil {
		return RoomMessagesPage{}, fmt.Errorf("room messages members: %w", err)
	}
	members := map[uuid.UUID]RoomMembership{}
	for _, m := range ms {
		members[m.RoomID], page.Members = m, m
	}
	if page.Profiles, err = s.Profiles.Profiles(ctx, req.Actor, memberActors(members)); err != nil {
		return RoomMessagesPage{}, fmt.Errorf("room messages profiles: %w", err)
	}
	return page, nil
}

// historyPage reads one page of M2's history from cursor in wire order (oldest first forwards, newest first
// backwards) and the cursor that continues it ("" at the end).
func (s *reading) historyPage(ctx context.Context, q MessageReadQuery, cursor string, forward bool, limit int) ([]MessageView, string, error) {
	limit = min(max(limit, 1), roomHistoryPageLimit)
	if forward {
		q.First, q.After = limit, cursor
	} else {
		q.Last, q.Before = limit, cursor
	}
	doc, err := s.Messages.ReadMessages(ctx, q)
	if err != nil {
		return nil, "", err
	}
	events := make([]MessageView, 0, len(doc.Page.Edges))
	for _, e := range doc.Page.Edges {
		events = append(events, e.Node)
	}
	var next string
	info := doc.Page.PageInfo
	switch {
	case forward && info.HasNextPage && info.EndCursor != nil:
		next = *info.EndCursor
	case !forward && info.HasPreviousPage && info.StartCursor != nil:
		next = *info.StartCursor
	}
	if !forward {
		slices.Reverse(events)
	}
	return events, next, nil
}
