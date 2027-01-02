package postgres

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// An incremental sync reads timelines and markers only for the rooms with a row its position does not show (C1).
// With nothing new it runs neither statement; after a message in one room it reads that room alone, and the page is
// what a read of every room returns: the other room has no events and the same unread counts.
func TestConversationSyncReadsHistoryOnlyForChangedRooms(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	viewer, peer, _ := creationTestActors(t, pool)
	formation := &app.ConversationService{Rooms: registeredStore(t, pgscope.New(pool))}
	create := func(invitee uuid.UUID) uuid.UUID {
		t.Helper()
		room, err := formation.CreateConversation(conversationCreateActor(ctx, peer),
			app.CreateConversationInput{Invitees: []uuid.UUID{invitee}})
		require.NoError(t, err)
		return room
	}
	quiet, busy := create(viewer), create(viewer)
	at := int64(0)
	post := func(room uuid.UUID) {
		t.Helper()
		at++
		payload, err := json.Marshal(map[string]any{"body": "Changed rooms", "refs": map[string][]uuid.UUID{"actors": {}, "subjects": {}}})
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,payload)
 SELECT $1,t.id,$2,$3,$4 FROM attribute_type t WHERE t.namespace='native' AND t.name='text' AND t.kind='message'`,
			room, peer, at, payload)
		require.NoError(t, err)
	}
	post(quiet)
	post(busy)

	trace := &writeEntryTrace{}
	config := pool.Config()
	config.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced))
	bound := conversationCreateActor(ctx, viewer)
	read := func(since *app.ConversationSnapshot) (app.ConversationSyncPage, map[string]int) {
		t.Helper()
		trace.mu.Lock()
		trace.queries = nil
		trace.mu.Unlock()
		page, err := store.ReadConversationSync(bound, app.ConversationSyncRead{ConversationRooms: []uuid.UUID{}, Limit: 10,
			Markers: true, Unread: true, Since: since})
		require.NoError(t, err)
		counts := make(map[string]int)
		trace.mu.Lock()
		defer trace.mu.Unlock()
		for _, sql := range trace.queries {
			if name, ok := strings.CutPrefix(sql, "-- name: "); ok {
				counts[strings.Fields(name)[0]]++
			}
		}
		return page, counts
	}
	rooms := func(page app.ConversationSyncPage) map[uuid.UUID]app.ConversationSyncRoom {
		out := make(map[uuid.UUID]app.ConversationSyncRoom, len(page.Rooms))
		for _, room := range page.Rooms {
			out[room.ID] = room
		}
		return out
	}

	first, counts := read(nil)
	require.Len(t, first.Rooms, 2)
	require.Zero(t, counts["NativeSyncChangedRooms"], "a read without a position reads every room")
	require.Equal(t, 1, counts["NativeSyncConversationTimeline"])
	require.Equal(t, 1, counts["ReadMatrixRoomMarkers"])
	unread := rooms(first)

	idle, counts := read(&first.Next)
	require.Equal(t, 1, counts["NativeSyncChangedRooms"])
	require.Zero(t, counts["NativeSyncConversationTimeline"], "nothing new: no timeline statement")
	require.Zero(t, counts["ReadMatrixRoomMarkers"]+counts["ReadMatrixRoomMarkersSince"], "nothing new: no marker statement")
	for id, room := range rooms(idle) {
		require.Empty(t, room.Timeline)
		require.Empty(t, room.Markers)
		require.Equal(t, unread[id].Unread, room.Unread, "unread counts stay exact for every room")
	}

	post(busy)
	changed, counts := read(&first.Next)
	require.Equal(t, 1, counts["NativeSyncConversationTimeline"])
	require.Equal(t, 1, counts["ReadMatrixRoomMarkersSince"], "a position reads only the changed markers")
	require.Zero(t, counts["ReadMatrixRoomMarkers"])
	after := rooms(changed)
	require.Len(t, after[busy].Timeline, 1, "the changed room delivers its new row")
	require.Equal(t, 1, after[busy].NumLive)
	require.Empty(t, after[quiet].Timeline, "the quiet room has no events")
	require.Equal(t, unread[quiet].Unread, after[quiet].Unread)
	require.Equal(t, unread[busy].Unread.Notifications+1, after[busy].Unread.Notifications)
}

// A sync reports the reader's leave only for a room this device was served (C3): the leave query starts from those
// rooms, not from every conversation of the platform.
func TestConversationSyncReportsLeavesOfServedRooms(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	viewer, peer, _ := creationTestActors(t, pool)
	formation := &app.ConversationService{Rooms: store}
	create := func() uuid.UUID {
		t.Helper()
		room, err := formation.CreateConversation(conversationCreateActor(ctx, peer),
			app.CreateConversationInput{Invitees: []uuid.UUID{viewer}})
		require.NoError(t, err)
		return room
	}
	served, unserved := create(), create()
	bound := conversationCreateActor(ctx, viewer)
	before, err := store.ReadConversationSync(bound, app.ConversationSyncRead{ConversationRooms: []uuid.UUID{}, Limit: 1})
	require.NoError(t, err)
	matrix := app.WithMessageIdentity(bound, app.MessageIdentity{DeviceID: "leaves-device", Transport: app.MessageTransportMatrix,
		Authority: app.MessageAuthorityPlatformSession})
	leave := &app.NativeConversationLeaveService{Repository: store}
	require.NoError(t, leave.Leave(matrix, served))
	require.NoError(t, leave.Leave(matrix, unserved))

	page, err := store.ReadConversationSync(bound, app.ConversationSyncRead{ConversationRooms: []uuid.UUID{}, Limit: 1,
		Since: &before.Next, DeliveredMembers: map[uuid.UUID][]uuid.UUID{served: nil}})
	require.NoError(t, err)
	require.Empty(t, page.Rooms)
	require.Len(t, page.Left, 1, "only the served room reports its leave")
	require.Equal(t, served, page.Left[0].ScopeID)
	require.Equal(t, viewer.String(), *page.Left[0].StateKey)
}

// A classic sync continuing from its delivery record (KeepDelivered) reads the state of only the rooms with a row after
// its position, and keeps the others with the presence peers recorded for them (#325). A room recorded without its
// peers, as before #325, is read again when the sync asks for presence.
func TestConversationSyncKeepsDeliveredRooms(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	viewer, peer, _ := creationTestActors(t, pool)
	formation := &app.ConversationService{Rooms: registeredStore(t, pgscope.New(pool))}
	create := func() uuid.UUID {
		t.Helper()
		room, err := formation.CreateConversation(conversationCreateActor(ctx, peer),
			app.CreateConversationInput{Invitees: []uuid.UUID{viewer}})
		require.NoError(t, err)
		return room
	}
	quiet, busy := create(), create()
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	bound := conversationCreateActor(ctx, viewer)
	first, err := store.ReadConversationSync(bound, app.ConversationSyncRead{ConversationRooms: []uuid.UUID{}, Roster: true})
	require.NoError(t, err)
	require.Len(t, first.Rooms, 2)
	served := map[uuid.UUID][]uuid.UUID{quiet: nil, busy: nil}
	peers := map[uuid.UUID][]uuid.UUID{quiet: {viewer, peer}, busy: {viewer, peer}}
	read := func(peers map[uuid.UUID][]uuid.UUID) app.ConversationSyncPage {
		t.Helper()
		page, err := store.ReadConversationSync(bound, app.ConversationSyncRead{ConversationRooms: []uuid.UUID{}, Roster: true,
			Since: &first.Next, KeepDelivered: true, DeliveredMembers: served, DeliveredPeers: peers, PresenceWait: time.Second})
		require.NoError(t, err)
		return page
	}

	idle := read(peers)
	require.Empty(t, idle.Reread, "nothing changed: no room is read")
	require.Len(t, idle.Rooms, 2, "both rooms are kept")
	require.ElementsMatch(t, []uuid.UUID{viewer, peer}, idle.RoomFacts.PresencePeers(viewer), "a kept room's peers are its recorded ones")

	_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,payload)
 SELECT $1,t.id,$2,1,'{"body":"Kept rooms","refs":{"actors":[],"subjects":[]}}' FROM attribute_type t
 WHERE t.namespace='native' AND t.name='text' AND t.kind='message'`, busy, peer)
	require.NoError(t, err)
	changed := read(peers)
	require.Equal(t, map[uuid.UUID]bool{busy: true}, changed.Reread, "the room with a new row is read")
	require.Equal(t, busy, changed.Rooms[0].ID, "the rooms read come first")

	unrecorded := read(map[uuid.UUID][]uuid.UUID{busy: {viewer, peer}})
	require.Equal(t, map[uuid.UUID]bool{busy: true, quiet: true}, unrecorded.Reread, "a room recorded without its peers is read")

	require.NoError(t, store.UpdateMatrixPushSettings(bound, func(settings *kind.PushSettings) error {
		settings.Content = append(settings.Content, kind.PushRule{ID: "kept", Enabled: true, Actions: json.RawMessage(`[]`), Pattern: "kept"})
		return nil
	}))
	require.Equal(t, map[uuid.UUID]bool{busy: true, quiet: true}, read(peers).Reread,
		"an account-level push rule change counts every conversation's unread events again (#450)")

	_, err = store.ReadConversationSync(bound, app.ConversationSyncRead{Roster: true,
		Since: &first.Next, KeepDelivered: true, DeliveredMembers: served, DeliveredPeers: peers})
	require.ErrorIs(t, err, domain.ErrInvalid, "a continuing read that names no conversations is refused, as a full one is (#330)")
}

// A sliding sync continuing from its delivery record keeps, like classic, the direct and group rooms without a row or a
// mark after its position, held ones included, each listed by the activity its scope read gives it: an idle poll reads
// no room state, roster or unread count, and the kept rooms' recorded peers stay its presence peers (#22). It reads a
// room with a new row and a kept room a window selects without Keep (keeping its room account data); a room it was
// never served stays unread while no window shows it.
func TestSlidingSyncKeepsDeliveredRooms(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	viewer, peer, _ := creationTestActors(t, pool)
	formation := &app.ConversationService{Rooms: registeredStore(t, pgscope.New(pool))}
	create := func() uuid.UUID {
		t.Helper()
		room, err := formation.CreateConversation(conversationCreateActor(ctx, peer),
			app.CreateConversationInput{Invitees: []uuid.UUID{viewer}})
		require.NoError(t, err)
		return room
	}
	quiet, busy := create(), create()
	bound := conversationCreateActor(ctx, viewer)
	require.NoError(t, registeredStore(t, pgscope.New(pool)).SetMatrixRoomTag(bound, quiet, "u.kept", &app.MatrixRoomTag{}))

	trace := &writeEntryTrace{}
	config := pool.Config()
	config.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced)).WithNativeRoster(ReadNativeRosterHolders)
	var listed map[uuid.UUID]int64
	read := func(since *app.ConversationSnapshot, windows map[uuid.UUID]app.ConversationSyncWindow, served map[uuid.UUID][]uuid.UUID,
	) (app.ConversationSyncPage, map[string]int) {
		t.Helper()
		trace.mu.Lock()
		trace.queries = nil
		trace.mu.Unlock()
		req := app.ConversationSyncRead{ConversationRooms: []uuid.UUID{quiet, busy}, Roster: true, Lazy: true, RoomTags: true,
			Since: since, KeepDelivered: true, DeliveredMembers: served,
			DeliveredPeers: map[uuid.UUID][]uuid.UUID{quiet: {viewer, peer}, busy: {viewer, peer}},
			SelectRooms: func(rooms []app.ConversationSyncRoom) map[uuid.UUID]app.ConversationSyncWindow {
				listed = make(map[uuid.UUID]int64, len(rooms))
				for _, room := range rooms {
					listed[room.ID] = room.Activity
				}
				return windows
			}}
		page, err := store.ReadConversationSync(bound, req)
		require.NoError(t, err)
		counts := make(map[string]int)
		trace.mu.Lock()
		defer trace.mu.Unlock()
		for _, sql := range trace.queries {
			if name, ok := strings.CutPrefix(sql, "-- name: "); ok {
				counts[strings.Fields(name)[0]]++
			}
		}
		return page, counts
	}
	reread := func(page app.ConversationSyncPage) []uuid.UUID { return slices.Collect(maps.Keys(page.Reread)) }
	keep := map[uuid.UUID]app.ConversationSyncWindow{quiet: {Limit: 1, Keep: true}, busy: {Limit: 1, Keep: true}}
	both := map[uuid.UUID][]uuid.UUID{quiet: nil, busy: nil}

	first, _ := read(nil, map[uuid.UUID]app.ConversationSyncWindow{quiet: {Limit: 1, Fresh: true}, busy: {Limit: 1, Fresh: true}}, nil)
	require.Len(t, first.Rooms, 2)
	delivered := maps.Clone(listed)

	idle, counts := read(&first.Next, keep, both)
	require.NotNil(t, idle.Reread)
	require.Empty(t, idle.Reread, "nothing changed: no room is read")
	require.Len(t, idle.Rooms, 2, "both rooms are kept")
	require.Equal(t, delivered, listed, "a kept room is listed by its activity")
	for _, name := range []string{"NativeProjectedNodes", "NativeSyncConversationRooms", "NativeRosterRooms", "NativeRosterCandidates",
		"NativeSyncUnread", "NativeSyncConversationTimeline"} {
		require.Zero(t, counts[name], "an idle poll runs no %s", name)
	}
	require.ElementsMatch(t, []uuid.UUID{viewer, peer}, idle.RoomFacts.PresencePeers(viewer), "a kept room's peers are its recorded ones")

	_, err = pool.Exec(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,payload)
 SELECT $1,t.id,$2,$3,'{"body":"Kept rooms","refs":{"actors":[],"subjects":[]}}' FROM attribute_type t
 WHERE t.namespace='native' AND t.name='text' AND t.kind='message'`, busy, peer, delivered[busy]+1000)
	require.NoError(t, err)
	changed, counts := read(&first.Next, keep, both)
	require.Equal(t, []uuid.UUID{busy}, reread(changed), "the room with a new row is read")
	require.Equal(t, delivered[busy]+1000, listed[busy], "the room read is listed by its new activity")
	require.Equal(t, delivered[quiet], listed[quiet])
	require.Equal(t, 1, counts["NativeSyncConversationRooms"])
	require.Equal(t, 1, counts["NativeSyncChangedRooms"], "the read lists its changed rooms once")
	require.Len(t, changed.Rooms[0].Timeline, 1, "the changed room delivers its new row")
	require.NotNil(t, changed.Rooms[0].Unread)
	after, _ := read(&changed.Next, keep, both)
	require.Empty(t, after.Reread, "nothing changed since")
	require.Equal(t, delivered[busy]+1000, listed[busy], "a kept room is listed by its current activity, not the one delivered")

	unkept, _ := read(&first.Next, map[uuid.UUID]app.ConversationSyncWindow{quiet: {Limit: 1}, busy: {Limit: 1, Keep: true}}, both)
	require.ElementsMatch(t, []uuid.UUID{quiet, busy}, reread(unkept), "a kept room a window does not keep is read")
	for _, room := range unkept.Rooms {
		require.NotNil(t, room.Unread, "every room read has its unread counts")
		if room.ID == quiet {
			require.True(t, room.Tags["u.kept"], "the room read keeps the room account data read with the list")
		}
	}

	unsent, _ := read(&changed.Next, map[uuid.UUID]app.ConversationSyncWindow{busy: {Limit: 1, Keep: true}}, map[uuid.UUID][]uuid.UUID{busy: nil})
	require.Empty(t, unsent.Reread, "a room never served that no window shows is not read")
	require.Equal(t, delivered[quiet], listed[quiet], "it is still listed, by its activity")
}
