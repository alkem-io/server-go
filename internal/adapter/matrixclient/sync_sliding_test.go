package matrixclient

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

type slidingDeliveryFixture struct {
	rows      map[uuid.UUID][]byte
	refreshAt time.Time
	saves     *int
}

func (d slidingDeliveryFixture) ReadMatrixDelivery(_ context.Context, key uuid.UUID) ([]byte, time.Time, error) {
	return d.rows[key], d.refreshAt, nil
}

func (d slidingDeliveryFixture) SaveMatrixDelivery(_ context.Context, key, replaces uuid.UUID, before, after []byte) (bool, error) {
	if string(d.rows[key]) != string(before) {
		return false, nil
	}
	if before == nil {
		delete(d.rows, replaces)
	}
	if d.saves != nil {
		(*d.saves)++
	}
	if after != nil {
		d.rows[key] = after
	}
	return true, nil
}

type slidingReaderFixture struct {
	rooms       []app.ConversationSyncRoom
	windows     map[uuid.UUID]app.ConversationSyncWindow
	page        app.ConversationSnapshot
	viewer      uuid.UUID
	profiles    map[uuid.UUID]app.SyncProfile
	preferences map[string]json.RawMessage
	mutedRooms  []uuid.UUID
	left        []app.MessageRecord
	afterRead   func()
	last        app.ConversationSyncRead
	joined      map[uuid.UUID][]uuid.UUID
}

func (f *slidingReaderFixture) ReadConversationSync(_ context.Context, req app.ConversationSyncRead) (app.ConversationSyncPage, error) {
	if f.afterRead != nil {
		defer f.afterRead()
	}
	f.last = req
	if req.SelectRooms != nil { // a classic sync selects no rooms
		f.windows = req.SelectRooms(f.rooms)
	}
	page := app.ConversationSyncPage{Next: f.page, Preferences: f.preferences, MutedRooms: f.mutedRooms, Left: f.left,
		RoomFacts: &app.SyncRoomFacts{Members: make(map[uuid.UUID]app.RoomMembership), Profiles: f.profiles, Joined: maps.Clone(f.joined)}}
	for _, r := range f.rooms {
		cfg, selected := f.windows[r.ID]
		if !selected {
			continue
		}
		if cfg.Fresh && cfg.Limit > 0 && r.IsConversation {
			r.Timeline = []app.MessageRecord{{ID: uuid.New(), ScopeID: r.ID, Kind: "text", SenderID: &f.viewer,
				OriginServerTS: time.UnixMilli(r.Activity), Payload: json.RawMessage(`{"body":"backfill"}`)}}
		}
		page.Rooms = append(page.Rooms, r)
		page.RoomFacts.Members[r.ID] = app.RoomMembership{Joined: true, PowerLevels: app.RoomPowerLevels{Events: map[string]int{}},
			Members: []app.RoomMember{{ActorID: f.viewer, Membership: "join"}}}
	}
	return page, nil
}

func (*slidingReaderFixture) ReadConversationContext(context.Context, app.RoomContextRequest) (app.RoomContextPage, error) {
	return app.RoomContextPage{}, nil
}

type slidingTypingFixture struct {
	app.SyncTyping
	actors map[uuid.UUID][]uuid.UUID
}

func (f *slidingTypingFixture) Typists(context.Context, []uuid.UUID, time.Time) (map[uuid.UUID][]uuid.UUID, time.Time, error) {
	return f.actors, time.Time{}, nil
}

type slidingTestReply struct {
	Pos        string                     `json:"pos"`
	ErrCode    string                     `json:"errcode"`
	Error      string                     `json:"error"`
	Rooms      map[string]json.RawMessage `json:"rooms"`
	Extensions map[string]json.RawMessage `json:"extensions"`
	Lists      map[string]struct {
		Count int
		Ops   []struct {
			RoomIDs []string `json:"room_ids"`
		}
	}
}

func TestSlidingSyncDeliversPushRulesOnceToAnExistingCursor(t *testing.T) {
	ctx, sess := platformEntryContext()
	reader := &slidingReaderFixture{viewer: sess.ActorID, preferences: chatFolders(showOnline(true)),
		page: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}}
	post := slidingFixture(t, MatrixIDs{Server: "fixture.test", System: uuid.New()}, ctx, reader, nil)
	const request = `{"extensions":{"account_data":{"enabled":true}}}`
	before := post("", request, http.StatusOK)
	require.Contains(t, string(before.Extensions["account_data"]), `"type":"io.alkemio.chat.presence"`)
	require.Contains(t, string(before.Extensions["account_data"]), `"type":"io.alkemio.chat_folders"`)
	require.NotContains(t, string(before.Extensions["account_data"]), pushRulesType)

	reader.mutedRooms = []uuid.UUID{} // Push rules are available after the server upgrades.
	first := post(before.Pos, request, http.StatusOK)
	require.Equal(t, 1, strings.Count(string(first.Extensions["account_data"]), `"type":"m.push_rules"`))
	unchanged := post(first.Pos, request, http.StatusOK)
	require.NotContains(t, string(unchanged.Extensions["account_data"]), pushRulesType)
}

func TestSimplifiedSlidingUsesOnlyCurrentRequestAndAuthorizedWindows(t *testing.T) {
	ctx, sess := platformEntryContext()
	ids := MatrixIDs{Server: "fixture.test", System: uuid.New()}
	direct, space, omitted := uuid.New(), uuid.New(), uuid.New()
	rooms := []app.ConversationSyncRoom{
		{ID: space, Activity: 1, State: app.RoomComputedState{IsSpace: true, Name: "Space"}},
		{ID: omitted, Activity: 2, IsConversation: true},
		{ID: direct, Activity: 3, IsConversation: true, DirectPeer: uuid.New(), State: app.RoomComputedState{ParentID: &space}},
	}
	reader := &slidingReaderFixture{viewer: sess.ActorID, rooms: rooms, page: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}}
	post := slidingFixture(t, ids, ctx, reader, nil)
	initial := post("", fmt.Sprintf(`{"conn_id":"rooms","lists":{
	 "one":{"ranges":[[0,0]],"timeline_limit":1,"required_state":[["m.room.create",""],["m.space.parent","*"]]},
	 "spaces":{"ranges":[[0,0]],"filters":{"room_types":["m.space"]}}},
	 "room_subscriptions":{%q:{"timeline_limit":75}}}`, ids.Room(uuid.New())), http.StatusOK)
	require.Equal(t, 3, initial.Lists["one"].Count)
	require.Equal(t, []string{ids.Room(direct)}, initial.Lists["one"].Ops[0].RoomIDs)
	require.Equal(t, 1, initial.Lists["spaces"].Count)
	require.Len(t, initial.Rooms, 2)
	require.Contains(t, string(initial.Rooms[ids.Room(direct)]), "m.space.parent")
	require.Contains(t, string(initial.Rooms[ids.Room(space)]), "Space")
	require.Equal(t, map[uuid.UUID]app.ConversationSyncWindow{
		direct: {Limit: 1, Fresh: true}, space: {Fresh: true},
	}, reader.windows)

	expanded := post(initial.Pos, fmt.Sprintf(`{"conn_id":"rooms","room_subscriptions":{%q:{"timeline_limit":50,"required_state":[["m.room.member","$LAZY"]]}}}`,
		ids.Room(direct)), http.StatusOK)
	require.Equal(t, map[uuid.UUID]app.ConversationSyncWindow{direct: {Limit: 50, Fresh: true}}, reader.windows)
	require.Len(t, expanded.Rooms, 1)
	require.Contains(t, string(expanded.Rooms[ids.Room(direct)]), "backfill")
	require.NotContains(t, string(expanded.Rooms[ids.Room(direct)]), `"type":"m.space.parent"`, "withholding a retained edge is not clearing it")

	next := post(expanded.Pos, `{"conn_id":"rooms","extensions":{"to_device":{"enabled":true},"e2ee":{"enabled":true},"unknown":{"enabled":true}}}`, http.StatusOK)
	require.Empty(t, reader.windows)
	require.Empty(t, next.Rooms)
	require.Len(t, next.Extensions, 2)
	require.Contains(t, string(next.Extensions["to_device"]), `"events":[]`)
	require.Contains(t, string(next.Extensions["e2ee"]), `"device_one_time_keys_count":{}`)
	reader.rooms = rooms[:2]
	removed := post(next.Pos, `{"conn_id":"rooms"}`, http.StatusOK)
	require.Len(t, removed.Rooms, 1)
	require.Contains(t, string(removed.Rooms[ids.Room(direct)]), `"membership":"leave"`)
	require.NotContains(t, removed.Rooms, ids.Room(omitted), "only rooms previously delivered may get removals")
	require.NotContains(t, post(next.Pos, `{"conn_id":"different"}`, http.StatusBadRequest).Rooms, ids.Room(direct))
	post("unknown", `{"conn_id":"rooms"}`, http.StatusBadRequest)
	post("", `{"lists":{"bad":{"ranges":[[0,1,2]]}}}`, http.StatusBadRequest)
}

func TestSimplifiedSlidingTypingClearsAfterLastTypist(t *testing.T) {
	ctx, sess := platformEntryContext()
	room := uuid.New()
	ids := MatrixIDs{Server: "fixture.test", System: uuid.New()}
	reader := &slidingReaderFixture{viewer: sess.ActorID, rooms: []app.ConversationSyncRoom{{ID: room}},
		page: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}}
	typing := &slidingTypingFixture{actors: map[uuid.UUID][]uuid.UUID{room: {sess.ActorID}}}
	post := slidingFixture(t, ids, ctx, reader, typing)
	body := fmt.Sprintf(`{"room_subscriptions":{%q:{}}, "extensions":{"typing":{"enabled":true}}}`, ids.Room(room))
	active := post("", body, http.StatusOK)
	require.Contains(t, string(active.Extensions["typing"]), ids.User(sess.ActorID))
	delete(typing.actors, room)
	cleared := post(active.Pos, body, http.StatusOK)
	require.Contains(t, string(cleared.Extensions["typing"]), `"user_ids":[]`)
	unchanged := post(cleared.Pos, body, http.StatusOK)
	require.JSONEq(t, `{"rooms":{}}`, string(unchanged.Extensions["typing"]))
}

func TestSimplifiedSlidingCannotSkipStateWhenAResponseIsLost(t *testing.T) {
	ctx, sess := platformEntryContext()
	room := uuid.New()
	ids := MatrixIDs{Server: "fixture.test", System: uuid.New()}
	reader := &slidingReaderFixture{viewer: sess.ActorID,
		rooms: []app.ConversationSyncRoom{{ID: room, State: app.RoomComputedState{Name: "Original"}}},
		page:  app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}}
	post := slidingFixture(t, ids, ctx, reader, nil)
	body := fmt.Sprintf(`{"room_subscriptions":{%q:{"required_state":[["m.room.name",""]]}}}`, ids.Room(room))
	first := post("", body, http.StatusOK)
	reader.rooms[0].State.Name = "Changed"
	require.Contains(t, string(post(first.Pos, body, http.StatusOK).Rooms[ids.Room(room)]), "Changed")
	// The latest row remembers Changed, but the client only received Original.
	resumed := post(first.Pos, body, http.StatusOK)
	require.Contains(t, string(resumed.Rooms[ids.Room(room)]), "Changed")
	require.Empty(t, post(resumed.Pos, body, http.StatusOK).Rooms)
}

func TestSlidingFiltersReceiptAndAccountDataToRequestedRooms(t *testing.T) {
	ctx, sess := platformEntryContext()
	ids := MatrixIDs{Server: "fixture.test", System: uuid.New()}
	room, other, peer, avatar := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	target, hiddenTarget := uuid.New(), uuid.New()
	avatarState := app.RoomComputedState{AvatarLocatorID: &avatar}
	fullyRead := "m.fully_read"
	data := func(event uuid.UUID) []app.SyncStateRecord {
		return []app.SyncStateRecord{
			{Kind: "receipt", Channel: "receipt", WireType: "m.read.private", SenderID: &sess.ActorID,
				RelationID: &event, CreatedAt: time.Unix(20, 0), Payload: json.RawMessage(`{"category":"main"}`)},
			{Kind: "fully_read", Channel: "account_data", StateKey: &fullyRead, RelationID: &event},
		}
	}
	fake := &slidingReaderFixture{
		viewer: sess.ActorID, page: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"},
		rooms: []app.ConversationSyncRoom{
			{ID: room, Activity: 3, IsConversation: true, DirectPeer: peer, Others: 1, State: avatarState,
				Heroes: []app.ConversationHero{{ActorID: peer, DisplayName: "Conversation partner"}},
				Unread: &app.ConversationUnread{Notifications: 4, Highlights: 1}, Markers: data(target),
				TagData: json.RawMessage(`{"tags":{"m.favourite":{"order":0.2}}}`), MarkedUnread: json.RawMessage(`{"unread":true}`)},
			{ID: other, Activity: 2, Markers: data(hiddenTarget), TagData: json.RawMessage(`{"tags":{"m.lowpriority":{}}}`),
				MarkedUnread: json.RawMessage(`{"unread":false}`)},
		},
		profiles:    map[uuid.UUID]app.SyncProfile{peer: {AvatarLocatorID: &avatar}},
		preferences: map[string]json.RawMessage{"recent_emoji": json.RawMessage(`{"recent_emoji":[{"emoji":"👍","total":2}]}`)},
	}
	post := slidingFixture(t, ids, ctx, fake, nil)
	body := fmt.Sprintf(`{"lists":{"all":{"ranges":[[0,1]],"required_state":[["m.room.member","*"]]}},
      "room_subscriptions":{%q:{}},
      "extensions":{"receipts":{"enabled":true,"lists":[],"rooms":[%q]},
        "account_data":{"enabled":true,"lists":[],"rooms":[%q]}}}`, ids.Room(room), ids.Room(room), ids.Room(room))
	response := post("", body, http.StatusOK)
	require.Len(t, response.Rooms, 2)
	require.True(t, fake.windows[room].FullRoster)
	var joined map[string]any
	require.NoError(t, json.Unmarshal(response.Rooms[ids.Room(room)], &joined))
	require.Equal(t, ids.Media(avatar), joined["avatar"])
	require.EqualValues(t, 4, joined["notification_count"])
	require.EqualValues(t, 1, joined["highlight_count"])
	require.Equal(t, []any{map[string]any{
		"user_id": ids.User(peer), "displayname": "Conversation partner", "avatar_url": ids.Media(avatar),
	}}, joined["heroes"])
	receipts, account := string(response.Extensions["receipts"]), string(response.Extensions["account_data"])
	require.Contains(t, receipts, Event(target))
	require.Contains(t, receipts, "m.read.private")
	require.NotContains(t, receipts, Event(hiddenTarget))
	require.Contains(t, account, Event(target))
	require.Contains(t, account, "m.favourite")
	require.Contains(t, account, `{"content":{"unread":true},"type":"m.marked_unread"}`)
	require.Contains(t, account, recentEmojiAlias)
	require.NotContains(t, account, Event(hiddenTarget))
	require.NotContains(t, account, "m.lowpriority")
	require.NotContains(t, account, `"unread":false`, "a room outside the extension carries no flag")

	fake.page.SystemIdentifier++
	post(response.Pos, body, http.StatusBadRequest)
	post("", body, http.StatusOK)
}

func TestSlidingSyncsChatsPlusNamedAndSubscribedRooms(t *testing.T) {
	ctx, sess := platformEntryContext()
	sess.Authority = app.MessageAuthorityBearer
	ids := MatrixIDs{Server: "fixture.test", System: uuid.New()}
	chat, named, subscribed := uuid.New(), uuid.New(), uuid.New()
	reader := &slidingReaderFixture{viewer: sess.ActorID, page: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"},
		rooms: []app.ConversationSyncRoom{{ID: chat, Activity: 1, IsConversation: true}}}
	post := slidingFixture(t, ids, WithSession(ctx, sess), reader, nil)
	const list = `"lists":{"all":{"ranges":[[0,9]]}}`
	chats := post("", `{"conn_id":"c",`+list+`}`, http.StatusOK)
	require.Equal(t, []uuid.UUID{}, reader.last.ConversationRooms, "naming no room syncs the chats only")
	require.Equal(t, 1, chats.Lists["all"].Count)

	reader.rooms = append(reader.rooms, app.ConversationSyncRoom{ID: named, Activity: 2}, app.ConversationSyncRoom{ID: subscribed, Activity: 3})
	body := fmt.Sprintf(`{"conn_id":"c",%s,"io.alkemio.rooms":[%q,%q],"room_subscriptions":{%q:{}}}`, list, ids.Room(named), ids.Room(named), ids.Room(subscribed))
	scoped := post(chats.Pos, body, http.StatusOK)
	require.ElementsMatch(t, []uuid.UUID{named, subscribed}, reader.last.ConversationRooms)
	require.Nil(t, reader.last.Since, "a changed room set restarts the connection")
	require.Contains(t, string(scoped.Rooms[ids.Room(chat)]), `"initial":true`)
	require.Equal(t, 3, scoped.Lists["all"].Count)

	same := post(scoped.Pos, body, http.StatusOK)
	require.NotNil(t, reader.last.Since, "the same room set keeps the position")
	unsubscribed := fmt.Sprintf(`{"conn_id":"c",%s,"io.alkemio.rooms":[%q]}`, list, ids.Room(named))
	dropped := post(same.Pos, unsubscribed, http.StatusOK)
	require.NotNil(t, reader.last.Since, "subscriptions do not reset the position")
	require.Contains(t, reader.last.ConversationRooms, subscribed, "a room the connection holds stays in the read")
	require.NotContains(t, dropped.Rooms, ids.Room(subscribed), "dropping a subscription is not a leave")
	require.Equal(t, 2, dropped.Lists["all"].Count, "a room held only by the connection is out of the lists")
	reader.rooms = reader.rooms[:2]
	revoked := post(dropped.Pos, unsubscribed, http.StatusOK)
	require.Contains(t, string(revoked.Rooms[ids.Room(subscribed)]), `"membership":"leave"`, "lost access is still a leave")

	reader.last = app.ConversationSyncRead{}
	require.Equal(t, "M_INVALID_PARAM", post("", `{"io.alkemio.rooms":["not-a-room"]}`, http.StatusBadRequest).ErrCode)
	require.Equal(t, "M_BAD_JSON", post("", `{"io.alkemio.rooms":"`+ids.Room(named)+`"}`, http.StatusBadRequest).ErrCode)
	require.Nil(t, reader.last.SelectRooms, "a rejected room set never reads room data")
}

// A timeline_limit above the sliding sync maximum of 500 is served as a full page of 500, never refused
// (alkem-io/server-go#237).
func TestSlidingTimelineLimitAboveTheMaximumIsServedAsAFullPage(t *testing.T) {
	ctx, sess := platformEntryContext()
	ids := MatrixIDs{Server: "fixture.test"}
	direct := uuid.New()
	rooms := []app.ConversationSyncRoom{{ID: direct, Activity: 1, IsConversation: true, DirectPeer: uuid.New()}}
	reader := &slidingReaderFixture{viewer: sess.ActorID, rooms: rooms, page: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}}
	post := slidingFixture(t, ids, ctx, reader, nil)
	for _, limit := range []int{501, 1001, 1 << 30} {
		post("", fmt.Sprintf(`{"conn_id":"rooms","lists":{"one":{"ranges":[[0,0]],"timeline_limit":%d}}}`, limit), http.StatusOK)
		require.Equal(t, map[uuid.UUID]app.ConversationSyncWindow{direct: {Limit: 500, Fresh: true}}, reader.windows, "timeline_limit %d", limit)
	}
	post("", fmt.Sprintf(`{"room_subscriptions":{%q:{"timeline_limit":100000}}}`, ids.Room(direct)), http.StatusOK)
	require.Equal(t, map[uuid.UUID]app.ConversationSyncWindow{direct: {Limit: 500, Fresh: true}}, reader.windows)
}

// MSC4186 gives conn_id no length, and neither does Synapse: a 40-character one opens and continues its connection.
func TestSlidingAcceptsALongConnectionID(t *testing.T) {
	ctx, sess := platformEntryContext()
	reader := &slidingReaderFixture{viewer: sess.ActorID, page: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}}
	post := slidingFixture(t, MatrixIDs{Server: "fixture.test", System: uuid.New()}, ctx, reader, nil)
	body := fmt.Sprintf(`{"conn_id":%q}`, strings.Repeat("c", 40))
	first := post("", body, http.StatusOK)
	require.NotEmpty(t, post(first.Pos, body, http.StatusOK).Pos)
}

func TestSlidingRejectsInvalidRequestBeforeReadingTheRoomList(t *testing.T) {
	ctx, sess := platformEntryContext()
	ids := MatrixIDs{Server: "fixture.test"}
	reader := &slidingReaderFixture{viewer: sess.ActorID}
	post := slidingFixture(t, ids, ctx, reader, nil)
	for _, body := range []string{
		fmt.Sprintf(`{"lists":{%q:{"ranges":[[0,0]]}}}`, strings.Repeat("l", 65)),
		`{"lists":{"rooms":{"required_state":[["m.room.name","$ME"]]}}}`,
		`{"lists":{"rooms":{"required_state":[["m.room.member"]]}}}`,
		`{"lists":{"rooms":{"required_state":[["","*"]]}}}`,
		fmt.Sprintf(`{"room_subscriptions":{%q:{"timeline_limit":-1}}}`, ids.Room(uuid.New())),
	} {
		require.Equal(t, "M_INVALID_PARAM", post("", body, http.StatusBadRequest).ErrCode)
	}
	lists := make([]string, 101)
	for i := range lists {
		lists[i] = fmt.Sprintf(`"l%d":{}`, i)
	}
	require.Equal(t, "too many lists: 101, maximum is 100", post("", `{"lists":{`+strings.Join(lists, ",")+`}}`, http.StatusBadRequest).Error)
	require.Equal(t, "list name is 65 bytes, maximum is 64",
		post("", fmt.Sprintf(`{"lists":{%q:{}}}`, strings.Repeat("l", 65)), http.StatusBadRequest).Error)
	require.Equal(t, "M_BAD_JSON", post("", `null`, http.StatusBadRequest).ErrCode)
	oversized := `{"padding":"` + strings.Repeat("x", 65536) + `"}`
	require.Equal(t, "M_TOO_LARGE", post("", oversized, http.StatusRequestEntityTooLarge).ErrCode)
	require.Nil(t, reader.windows, "rejected requests never read room data")
}

type slidingTestWake chan bool

func (w slidingTestWake) SubscribeActor(uuid.UUID) (<-chan bool, func([]app.ConversationSyncRoom), func()) {
	return w, func([]app.ConversationSyncRoom) {}, func() {}
}

func TestSlidingKeepsTheAdmissionForTheDurationOfThePoll(t *testing.T) {
	resolved := livePlatformResolution()
	resolver := &platformResolverWitness{result: resolved}
	gateway, err := NewGateway(&SessionAuth{Resolver: resolver, Devices: &platformDevicesWitness{}, Logger: zap.NewNop()}, nil, "https://platform.test", hubOrigins(nil))
	require.NoError(t, err)
	room := uuid.New()
	ids := MatrixIDs{Server: "fixture.test", System: uuid.New()}
	reader := &slidingReaderFixture{viewer: resolved.Actor.Effective, rooms: []app.ConversationSyncRoom{{ID: room}},
		page: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}}
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	wakes := make(slidingTestWake, 1)
	typing := &slidingTypingFixture{actors: map[uuid.UUID][]uuid.UUID{}}
	routes := &SyncRoutes{Envelopes: Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop(),
		MaxRequestBytes: 65536, MaxTimeout: time.Second,
		Deliveries: slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte)}}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: func(next http.Handler) http.Handler { return gateway.Admit(next, false) },
		Routes: func(r chi.Router) { routes.Sliding(r, reader, wakes, typing) }})
	body := fmt.Sprintf(`{"room_subscriptions":{%q:{"required_state":[["*","*"],["m.room.member","$LAZY"]]}},
 "extensions":{"typing":{"enabled":true}}}`, ids.Room(room))
	post := func(query string, status int) slidingTestReply {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "https://platform.test/_matrix/client"+slidingSyncPath+query, strings.NewReader(body))
		r.Header.Set("X-Alkemio-Client", "web")
		router.ServeHTTP(w, r)
		require.Equal(t, status, w.Code, w.Body.String())
		var response slidingTestReply
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		return response
	}
	require.Equal(t, "M_INVALID_PARAM", post("?timeout=-1", http.StatusBadRequest).ErrCode)
	require.Nil(t, reader.windows)
	response := post("", http.StatusOK)
	require.Contains(t, string(response.Rooms[ids.Room(room)]), "m.room.create")
	require.False(t, reader.windows[room].FullRoster, "wildcard state with lazy members never requests the full roster")

	reader.afterRead = func() {
		resolver.result = app.SessionResolution{State: app.SessionInvalid}
		reader.afterRead = nil
	}
	wakes <- false
	idle := post("?timeout=10&pos="+url.QueryEscape(response.Pos), http.StatusOK)
	require.Empty(t, idle.Rooms, "an idle poll does not repeat state")
	require.Empty(t, wakes)
	require.Equal(t, 3, resolver.calls, "one admission per request, including the poll that waited")
	refused := post("?timeout=1000&pos="+url.QueryEscape(idle.Pos), http.StatusUnauthorized)
	require.Equal(t, "M_UNKNOWN_TOKEN", refused.ErrCode)
	require.Empty(t, refused.Rooms)
	resolver.result = resolved
	const renamed = "Renamed during poll"
	reader.afterRead = func() {
		reader.rooms[0].State.Name = renamed
		reader.afterRead = nil
		wakes <- true
	}
	changed := post("?timeout=1000&pos="+url.QueryEscape(idle.Pos), http.StatusOK)
	require.Contains(t, string(changed.Rooms[ids.Room(room)]), renamed)
	require.NotContains(t, string(changed.Rooms[ids.Room(room)]), "m.room.create")
	require.Empty(t, wakes)
	require.Equal(t, 5, resolver.calls)
}

func TestSimplifiedSlidingUsesCommittedLeaveOnlyForDeliveredRooms(t *testing.T) {
	ctx, sess := platformEntryContext()
	room, unseen := uuid.New(), uuid.New()
	ids := MatrixIDs{Server: "fixture.test", System: uuid.New()}
	reader := &slidingReaderFixture{viewer: sess.ActorID,
		rooms: []app.ConversationSyncRoom{{ID: room, IsConversation: true}, {ID: unseen, IsConversation: true}},
		page:  app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}}
	post := slidingFixture(t, ids, ctx, reader, nil)
	body := fmt.Sprintf(`{"room_subscriptions":{%q:{}}}`, ids.Room(room))
	initial := post("", body, http.StatusOK)
	require.Contains(t, initial.Rooms, ids.Room(room))
	require.NotContains(t, initial.Rooms, ids.Room(unseen))

	member := sess.ActorID.String()
	leave := app.MessageRecord{ID: uuid.New(), ScopeID: room, Kind: "member", SenderID: &sess.ActorID, StateKey: &member,
		OriginServerTS: time.Unix(20, 0), Payload: json.RawMessage(`{"membership":"leave"}`)}
	unseenLeave := leave
	unseenLeave.ScopeID, unseenLeave.ID = unseen, uuid.New()
	reader.rooms = nil
	reader.left = []app.MessageRecord{leave, unseenLeave}
	left := post(initial.Pos, body, http.StatusOK)
	require.Len(t, left.Rooms, 1)
	require.Contains(t, string(left.Rooms[ids.Room(room)]), Event(leave.ID))
	require.Contains(t, string(left.Rooms[ids.Room(room)]), `"membership":"leave"`)
	require.NotContains(t, left.Rooms, ids.Room(unseen))
}

func slidingFixture(t *testing.T, ids MatrixIDs, ctx context.Context, reader ConversationReader,
	typing app.SyncTyping,
) func(string, string, int) slidingTestReply {
	t.Helper()
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &SyncRoutes{Envelopes: Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop(),
		MaxRequestBytes: 65536, Deliveries: slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte)}}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: func(r chi.Router) {
		routes.Sliding(r, reader, nil, typing)
	}})
	return func(pos, body string, status int) slidingTestReply {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "https://platform.test/_matrix/client"+slidingSyncPath+"?pos="+url.QueryEscape(pos), strings.NewReader(body)))
		require.Equal(t, status, w.Code, w.Body.String())
		var response slidingTestReply
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		return response
	}
}
