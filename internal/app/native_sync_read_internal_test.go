package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type syncWorld struct {
	mu        sync.Mutex
	nodes     map[uuid.UUID]ProjectedNode
	projected [][]uuid.UUID
	doc       MessageDocument
	read      MessageReadQuery
	data      map[[2]uuid.UUID]map[string]SyncStateRecord
	memberQs  []RoomMembershipQuery
	stateless map[uuid.UUID]bool
	public    map[uuid.UUID]bool
	anonErr   error
	roster    map[uuid.UUID][]RoomMember
	readUsers map[uuid.UUID]bool
	memberErr error
	hidden    map[uuid.UUID]bool
	projErr   error
	renderErr error
	rosterBy  map[uuid.UUID][]uuid.UUID
}

var errInjected = errors.New("injected dependency failure")

const (
	syncMemberType      = "m.room.member"
	syncPowerLevelsType = "m.room.power_levels"
)

func snapshotsOf(w *syncWorld) *scopedSnapshots {
	return &scopedSnapshots{r: SyncReaders{Stream: w, Projection: w, Messages: w, Membership: w, Profiles: w, Renderer: w}}
}

func newReadWorld(nodes ...ProjectedNode) (*syncWorld, *NativeSyncService) {
	w := &syncWorld{nodes: map[uuid.UUID]ProjectedNode{}}
	for _, node := range nodes {
		w.nodes[node.ID] = node
	}
	return w, &NativeSyncService{Snapshots: snapshotsOf(w)}
}

func (*syncWorld) Cleared(string) json.RawMessage { return json.RawMessage(`{}`) }

func (w *syncWorld) ProjectedNodes(_ context.Context, q ProjectionQuery) ([]ProjectedNode, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []ProjectedNode
	if w.projErr != nil {
		return nil, w.projErr
	}
	if q.IDs != nil {
		w.projected = append(w.projected, slices.Clone(q.IDs))
	}
	if q.ActorID == entity.AnonymousActorID { // the signed-out viewer's own content: readable where public, never joined
		for _, id := range q.IDs {
			if w.public[id] {
				out = append(out, ProjectedNode{ID: id, Readable: true})
			}
		}
		return out, nil
	}
	for id, n := range w.nodes {
		if q.IDs == nil || slices.Contains(q.IDs, id) {
			out = append(out, n)
		}
	}
	return out, nil
}

func (w *syncWorld) WorldReadable(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.anonErr != nil {
		return nil, w.anonErr
	}
	out := map[uuid.UUID]bool{}
	for _, id := range ids {
		if w.public[id] {
			out[id] = true
		}
	}
	return out, nil
}

func (w *syncWorld) ReadMessages(_ context.Context, q MessageReadQuery) (MessageDocument, error) {
	w.read = q
	return w.doc, nil
}

func (w *syncWorld) ReadRooms(context.Context, MessageCountQuery) ([]NativeRoom, error) {
	return nil, nil
}

func (w *syncWorld) MessageCounts(context.Context, MessageCountQuery) ([]MessageCount, error) {
	return nil, nil
}

func (w *syncWorld) Memberships(_ context.Context, q RoomMembershipQuery) ([]RoomMembership, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.memberQs = append(w.memberQs, q)
	if w.memberErr != nil {
		return nil, w.memberErr
	}
	out := make([]RoomMembership, 0, len(q.RoomIDs))
	for _, id := range q.RoomIDs {
		if w.hidden[id] {
			out = append(out, RoomMembership{RoomID: id, Exists: true})
			continue
		}
		n, ok := w.nodes[id]
		out = append(out, w.membership(q, id, ok, n.Joined))
	}
	return out, nil
}

func (w *syncWorld) membership(q RoomMembershipQuery, id uuid.UUID, readable, joined bool) RoomMembership {
	m := RoomMembership{RoomID: id, Exists: readable, Readable: readable, Joined: readable && joined,
		ProvenanceActors: w.rosterBy[id], Members: []RoomMember{{ActorID: q.ActorID, Membership: "join"}},
		PowerLevels: RoomPowerLevels{Users: map[uuid.UUID]int{q.ActorID: 0}}}
	if w.readUsers == nil || w.readUsers[id] {
		for _, r := range w.roster[id] {
			m.Members, m.PowerLevels.Users[r.ActorID] = append(m.Members, r), r.PowerLevel
		}
	} else {
		for _, d := range q.DeliveredMembers[id] {
			if d != q.ActorID {
				m.Members = append(m.Members, RoomMember{ActorID: d, Membership: "leave"})
			}
		}
	}
	for _, mem := range m.Members {
		if mem.Membership == "join" {
			m.JoinedCount++
		}
	}
	return m
}

func (w *syncWorld) AccountData(_ context.Context, actor, scope uuid.UUID, wireType string) (SyncStateRecord, bool, error) {
	rec, ok := w.data[[2]uuid.UUID{actor, scope}][wireType]
	return rec, ok, nil
}

func (w *syncWorld) RoomStates(_ context.Context, _ uuid.UUID, rooms []uuid.UUID, facts SyncRoomFacts) (map[uuid.UUID][]SyncStateEvent, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.renderErr != nil && len(rooms) > 0 {
		return nil, w.renderErr
	}
	out := map[uuid.UUID][]SyncStateEvent{}
	for _, id := range rooms {
		n, ok := w.nodes[id]
		if !ok || !n.Joined && !n.Readable || w.stateless[id] { // every readable viewer, joined or not
			continue
		}
		history := "shared"
		if facts.WorldReadable[id] {
			history = "world_readable"
		}
		st := []SyncStateEvent{{Type: "m.room.name", Content: json.RawMessage(`{"name":"` + n.Name + `"}`)},
			{Type: "m.room.history_visibility", Content: json.RawMessage(`{"history_visibility":"` + history + `"}`)}}
		if p := n.ProjectedParentID; p != nil {
			st = append(st, SyncStateEvent{Type: "m.space.parent", StateKey: "!" + p.String(), Ref: *p, Content: json.RawMessage(`{"via":["test"],"canonical":true}`)})
		}
		for cid, c := range w.nodes {
			if c.Joined && c.ProjectedParentID != nil && *c.ProjectedParentID == id {
				st = append(st, SyncStateEvent{Type: "m.space.child", StateKey: "!" + cid.String(), Ref: cid, Content: json.RawMessage(`{"via":["test"]}`)})
			}
		}
		membership, err := w.MembershipState(facts.Members[id], facts.Profiles)
		if err != nil {
			return nil, err
		}
		st = append(st, membership...)
		out[id] = st
	}
	return out, nil
}

func (w *syncWorld) MembershipState(m RoomMembership, _ map[uuid.UUID]SyncProfile) ([]SyncStateEvent, error) {
	users := map[string]int{}
	for id, level := range m.PowerLevels.Users {
		users[id.String()] = level
	}
	powers, err := json.Marshal(map[string]any{"users": users})
	if err != nil {
		return nil, err
	}
	out := make([]SyncStateEvent, 0, len(m.Members)+1)
	out = append(out, SyncStateEvent{Type: syncPowerLevelsType, Content: powers})
	for _, mem := range m.Members {
		out = append(out, SyncStateEvent{Type: syncMemberType, StateKey: "@" + mem.ActorID.String(), Ref: mem.ActorID,
			Content: json.RawMessage(`{"membership":"` + mem.Membership + `"}`)})
	}
	return out, nil
}

func (w *syncWorld) Profiles(_ context.Context, _ uuid.UUID, actors []uuid.UUID) (map[uuid.UUID]SyncProfile, error) {
	out := map[uuid.UUID]SyncProfile{}
	for _, id := range actors {
		out[id] = SyncProfile{DisplayName: id.String()[:4]}
	}
	return out, nil
}

func TestRoomMessagesDirectionAndContinuation(t *testing.T) {
	ctx := context.Background()
	viewer, room, sender := uuid.New(), uuid.New(), uuid.New()
	older, newer := "c1", "c2"
	view := func(pos int64) MessageEdge {
		return MessageEdge{Node: MessageView{Original: MessageRecord{ID: uuid.New(), OriginServerTS: time.UnixMilli(pos), SenderID: &sender}}}
	}
	w := &syncWorld{nodes: map[uuid.UUID]ProjectedNode{room: {ID: room, Joined: true}}}
	w.doc.Page = MessagePage{Edges: []MessageEdge{view(1), view(2)},
		PageInfo: MessagePageInfo{HasPreviousPage: true, StartCursor: &older, EndCursor: &newer}}
	svc := &NativeSyncService{Snapshots: snapshotsOf(w)}

	page, err := svc.RoomMessages(ctx, RoomMessagesRequest{Actor: viewer, Room: room, Cursor: "from", Limit: 500})
	require.NoError(t, err)
	assert.Equal(t, MessageReadQuery{ActorID: viewer, ScopeID: room, Mode: MessageReadTimeline, Last: 500, Before: "from"}, w.read)
	assert.Equal(t, []int64{2, 1}, []int64{page.Events[0].Original.OriginServerTS.UnixMilli(), page.Events[1].Original.OriginServerTS.UnixMilli()}, "newest first")
	assert.Equal(t, older, page.Next)
	assert.Contains(t, page.Profiles, viewer, "faces for the selected members")

	page, err = svc.RoomMessages(ctx, RoomMessagesRequest{Actor: viewer, Room: room, Cursor: "9", Forward: true})
	require.NoError(t, err)
	assert.Equal(t, MessageReadQuery{ActorID: viewer, ScopeID: room, Mode: MessageReadTimeline, First: 1, After: "9"}, w.read)
	assert.Empty(t, page.Next, "forward pages end where no newer history exists")
	assert.Equal(t, int64(1), page.Events[0].Original.OriginServerTS.UnixMilli(), "oldest first")
}

func TestAccountDataIsOwnedAndRoomScopedUnderRead(t *testing.T) {
	ctx := context.Background()
	viewer, room, hidden := uuid.New(), uuid.New(), uuid.New()
	w := &syncWorld{nodes: map[uuid.UUID]ProjectedNode{room: {ID: room, Readable: true}},
		data: map[[2]uuid.UUID]map[string]SyncStateRecord{
			{viewer, viewer}: {"m.direct": {Kind: "direct"}},
			{viewer, room}:   {"m.fully_read": {Kind: "fully_read"}},
		}}
	svc := &NativeSyncService{Snapshots: snapshotsOf(w)}

	rec, err := svc.AccountData(ctx, AccountDataQuery{Actor: viewer, WireType: "m.direct"})
	require.NoError(t, err)
	assert.Equal(t, "direct", rec.Kind)
	rec, err = svc.AccountData(ctx, AccountDataQuery{Actor: viewer, Room: &room, WireType: "m.fully_read"})
	require.NoError(t, err)
	assert.Equal(t, "fully_read", rec.Kind)
	_, err = svc.AccountData(ctx, AccountDataQuery{Actor: viewer, WireType: "m.fully_read"})
	assert.ErrorIs(t, err, domain.ErrNotFound, "a room value is not global")
	_, err = svc.AccountData(ctx, AccountDataQuery{Actor: viewer, Room: &hidden, WireType: "m.fully_read"})
	assert.ErrorIs(t, err, domain.ErrNotFound, "an absent room has no room data")
	w.memberErr = errInjected
	_, err = svc.AccountData(ctx, AccountDataQuery{Actor: viewer, Room: &room, WireType: "m.fully_read"})
	require.ErrorIs(t, err, errInjected, "room account data fails with its fresh membership verdict")
}

type contextReads struct {
	syncWorld
	docs  map[string]MessageDocument
	reads []MessageReadQuery
}

func (c *contextReads) ReadMessages(_ context.Context, q MessageReadQuery) (MessageDocument, error) {
	c.reads = append(c.reads, q)
	switch {
	case q.MessageID != nil:
		return c.docs["event"], nil
	case q.Before != "":
		return c.docs["before"], nil
	}
	return c.docs["after"], nil
}

func TestRoomContextReadsAroundTheEvent(t *testing.T) {
	ctx := context.Background()
	viewer, room, event := uuid.New(), uuid.New(), uuid.New()
	edge := func(pos int64) MessageEdge {
		return MessageEdge{Cursor: fmt.Sprint("c", pos), Node: MessageView{Original: MessageRecord{OriginServerTS: time.UnixMilli(pos)}}}
	}
	reads := &contextReads{docs: map[string]MessageDocument{
		"event":  {Page: MessagePage{Edges: []MessageEdge{edge(5)}}},
		"before": {Page: MessagePage{Edges: []MessageEdge{edge(3), edge(4)}}},
		"after":  {Page: MessagePage{Edges: []MessageEdge{edge(6), edge(7)}}},
	}}
	reads.nodes = map[uuid.UUID]ProjectedNode{}
	svc := &NativeSyncService{Snapshots: &scopedSnapshots{r: SyncReaders{Messages: reads, Membership: &reads.syncWorld, Profiles: &reads.syncWorld}}}

	page, err := svc.RoomContext(ctx, RoomContextRequest{Actor: viewer, Room: room, Event: event, Limit: 4})
	require.NoError(t, err)
	assert.Equal(t, int64(5), page.Event.Original.OriginServerTS.UnixMilli())
	assert.Equal(t, []int64{4, 3}, []int64{page.Before[0].Original.OriginServerTS.UnixMilli(), page.Before[1].Original.OriginServerTS.UnixMilli()}, "newest first")
	assert.Equal(t, []int64{6, 7}, []int64{page.After[0].Original.OriginServerTS.UnixMilli(), page.After[1].Original.OriginServerTS.UnixMilli()})
	assert.Equal(t, "c3", page.Start, "continue backwards from the oldest")
	assert.Equal(t, "c7", page.End, "continue forwards from the newest")
	require.Len(t, reads.reads, 3)
	assert.Equal(t, MessageReadQuery{ActorID: viewer, ScopeID: room, MessageID: &event, Mode: MessageReadTimeline, First: 1}, reads.reads[0])
	assert.Equal(t, "c5", reads.reads[1].Before)
	assert.Equal(t, 2, reads.reads[1].Last)
	assert.Equal(t, "c5", reads.reads[2].After)

	for _, limit := range []int{501, 1000, 1 << 30} {
		reads.reads = nil
		_, err = svc.RoomContext(ctx, RoomContextRequest{Actor: viewer, Room: room, Event: event, Limit: limit})
		require.NoError(t, err)
		require.Len(t, reads.reads, 3)
		assert.Equal(t, 250, reads.reads[1].Last, "limit %d is served as 500 events in all, split between the sides", limit)
		assert.Equal(t, 250, reads.reads[2].First, "limit %d", limit)
	}

	reads.reads = nil
	page, err = svc.RoomContext(ctx, RoomContextRequest{Actor: viewer, Room: room, Event: event})
	require.NoError(t, err)
	assert.Len(t, reads.reads, 1, "a bare event read touches nothing around it")
	assert.Equal(t, "c5", page.Start)

	reads.docs["event"] = MessageDocument{}
	_, err = svc.RoomContext(ctx, RoomContextRequest{Actor: viewer, Room: room, Event: event})
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

// Classic sync, sliding sync and a room's history each have their own maximum of 500 events a room; a larger limit is
// served as 500, a smaller one as asked (alkem-io/server-go#237).
func TestSyncTimelineLimitsAreServedPerList(t *testing.T) {
	room := uuid.New()
	for _, limit := range []int{501, 1000, 1 << 30} {
		assert.Equal(t, 500, ConversationSyncRead{Limit: limit}.TimelineLimit(), "classic sync, limit %d", limit)
		assert.Equal(t, 500, ConversationSyncRead{Room: &room, Limit: limit}.TimelineLimit(), "room history, limit %d", limit)
		assert.Equal(t, 500, SlidingTimelineLimit(limit), "sliding sync, timeline_limit %d", limit)
	}
	assert.Equal(t, 10, ConversationSyncRead{Limit: 10}.TimelineLimit())
	assert.Equal(t, 10, SlidingTimelineLimit(10))
}

func TestRoomStateServesOnlyHeldReadableRooms(t *testing.T) {
	ctx := context.Background()
	viewer, room, left := uuid.New(), uuid.New(), uuid.New()
	w := &syncWorld{nodes: map[uuid.UUID]ProjectedNode{room: {ID: room, Name: "r", Joined: true}, left: {ID: left, Joined: false}}}
	svc := &NativeSyncService{Snapshots: snapshotsOf(w)}

	view, err := svc.RoomState(ctx, viewer, room)
	require.NoError(t, err)
	assert.True(t, slices.ContainsFunc(view.Events, func(ev SyncStateEvent) bool { return ev.Type == "m.room.name" }))
	assert.Equal(t, room, view.Members.RoomID)
	_, err = svc.RoomState(ctx, viewer, left)
	assert.ErrorIs(t, err, domain.ErrForbidden)
	_, err = svc.RoomState(ctx, viewer, uuid.New())
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

type scopedSnapshots struct {
	r     SyncReaders
	calls atomic.Int64
}

func (s *scopedSnapshots) Snapshot(ctx context.Context, fn func(context.Context, SyncReaders) error) error {
	s.calls.Add(1)
	return fn(ctx, s.r)
}

func TestRoomStateServesTheAnonymousReadOnlyViewer(t *testing.T) {
	ctx := context.Background()
	public, private := uuid.New(), uuid.New()
	w, svc := newReadWorld(ProjectedNode{ID: public, EntityType: "room", Readable: true, Name: "P"})
	w.public = map[uuid.UUID]bool{public: true}
	anon := WithActor(ctx, ActorContext{Anonymous: true})
	view, err := svc.RoomState(anon, entity.AnonymousActorID, public)
	require.NoError(t, err)
	types := make([]string, 0, len(view.Events))
	for _, ev := range view.Events {
		types = append(types, ev.Type)
		if ev.Type == "m.room.history_visibility" {
			assert.JSONEq(t, `{"history_visibility":"world_readable"}`, string(ev.Content))
		}
	}
	assert.Contains(t, types, "m.room.name")

	_, err = svc.RoomState(ctx, uuid.New(), public)
	require.ErrorIs(t, err, domain.ErrForbidden, "a signed-in actor that does not hold the room is refused")
	_, err = svc.RoomState(anon, entity.AnonymousActorID, private)
	require.ErrorIs(t, err, domain.ErrNotFound, "an absent room has no peek")
}
