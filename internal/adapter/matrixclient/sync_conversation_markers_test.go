package matrixclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

type classicMarkerPage struct {
	requests []app.ConversationSyncRead
	page     app.ConversationSyncPage
}

func (f *classicMarkerPage) ReadConversationSync(_ context.Context, req app.ConversationSyncRead) (app.ConversationSyncPage, error) {
	f.requests = append(f.requests, req)
	return f.page, nil
}

func (*classicMarkerPage) ReadConversationContext(context.Context, app.RoomContextRequest) (app.RoomContextPage, error) {
	return app.RoomContextPage{}, nil
}

type classicMarkerIdleWakes struct{}

func (classicMarkerIdleWakes) SubscribeActor(uuid.UUID) (<-chan bool, func([]app.ConversationSyncRoom), func() (map[uuid.UUID]bool, bool), func()) {
	return nil, func([]app.ConversationSyncRoom) {}, func() (map[uuid.UUID]bool, bool) { return nil, true }, func() {}
}

func TestClassicMarkerOnlySyncReturnsBothReceiptCategories(t *testing.T) {
	ctx, sess := platformEntryContext()
	room, target := uuid.New(), uuid.New()
	ids := MatrixIDs{Server: "fixture.test"}
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	before := app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}
	_, scope, err := syncRoomScope(ids, nil)
	require.NoError(t, err)
	since, err := tokens.seal(tokenConversationSnapshot, conversationCursor{ConversationSnapshot: before, RoomScope: scope})
	require.NoError(t, err)
	now := time.Now()
	key := "m.fully_read"
	read := func(category string) app.SyncStateRecord {
		return app.SyncStateRecord{Kind: "receipt", Channel: "receipt", WireType: "m.read",
			SenderID: &sess.ActorID, RelationID: &target, CreatedAt: now,
			Payload: json.RawMessage(`{"category":"` + category + `"}`)}
	}
	fake := &classicMarkerPage{page: app.ConversationSyncPage{
		Next: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "9:9:"},
		Rooms: []app.ConversationSyncRoom{{ID: room, Markers: []app.SyncStateRecord{
			read("unthreaded"), read("main"),
			{Kind: "fully_read", Channel: "account_data", StateKey: &key, RelationID: &target},
		}}},
	}}
	sync := &SyncRoutes{Tokens: tokens, MaxTimeout: time.Millisecond, Logger: zap.NewNop(), Envelopes: Envelopes{IDs: ids}}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: sync.ConversationStrictRoutes(fake, classicMarkerIdleWakes{})}, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: sync.ConversationPeekRoutes(fake)})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync?timeout=30000&since="+url.QueryEscape(since), nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Len(t, fake.requests, 1, "a marker-only delta responds without another wait")
	require.True(t, fake.requests[0].Markers)
	require.Equal(t, &before, fake.requests[0].Since)
	var body struct {
		Rooms struct {
			Join map[string]struct {
				Ephemeral struct {
					Events []struct {
						Content map[string]map[string]map[string]map[string]any
					}
				}
				AccountData struct{ Events []json.RawMessage } `json:"account_data"`
			}
		}
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	result := body.Rooms.Join[ids.Room(room)]
	require.Len(t, result.Ephemeral.Events, 2)
	unthreaded := result.Ephemeral.Events[0].Content[Event(target)]["m.read"][ids.User(sess.ActorID)]
	require.Contains(t, unthreaded, "ts")
	require.NotContains(t, unthreaded, "thread_id")
	require.Equal(t, "main", result.Ephemeral.Events[1].Content[Event(target)]["m.read"][ids.User(sess.ActorID)]["thread_id"])
	require.Len(t, result.AccountData.Events, 1)
	require.JSONEq(t, `{"type":"m.fully_read","content":{"event_id":"`+Event(target)+`"}}`, string(result.AccountData.Events[0]))
}

func TestClassicReturnsStateChangeAndReadLossWithoutTimelineEvents(t *testing.T) {
	ctx, _ := platformEntryContext()
	room := uuid.New()
	ids := MatrixIDs{Server: "fixture.test", System: uuid.New()}
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	reader := &classicMarkerPage{page: app.ConversationSyncPage{
		Next:  app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"},
		Rooms: []app.ConversationSyncRoom{{ID: room, State: app.RoomComputedState{IsSpace: true, Name: "Before"}}},
	}}
	deliveries := slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte)}
	sync := &SyncRoutes{Tokens: tokens, MaxTimeout: time.Minute, MaxRequestBytes: 65536, Logger: zap.NewNop(),
		Envelopes: Envelopes{IDs: ids}, Deliveries: deliveries}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: sync.ConversationStrictRoutes(reader, classicMarkerIdleWakes{})}, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: sync.ConversationPeekRoutes(reader)})
	get := func(since string, want int) (string, string) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/_matrix/client/v3/sync?timeout=60000&since="+url.QueryEscape(since), nil))
		require.Equal(t, want, w.Code, w.Body.String())
		var response struct {
			Next string `json:"next_batch"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		return response.Next, w.Body.String()
	}

	since, _ := get("", http.StatusOK)
	reader.page.Rooms[0].State.Name = "After"
	next, renamed := get(since, http.StatusOK)
	require.Contains(t, renamed, `"name":"After"`)
	require.Len(t, reader.requests, 2, "a current name change releases the long poll")
	reader.page.Rooms = nil
	_, left := get(next, http.StatusOK)
	require.Contains(t, left, ids.Room(room))
	require.Contains(t, left, `"membership":"leave"`)
	require.Len(t, reader.requests, 3, "current READ loss releases the long poll")

	reader.page.Rooms = []app.ConversationSyncRoom{{ID: room}}
	sync.MaxRequestBytes = 128
	fresh, rebuilt := get("", http.StatusOK)
	require.NotEmpty(t, fresh)
	require.Contains(t, rebuilt, ids.Room(room), "the input limit does not cap server-generated state")
	require.Len(t, deliveries.rows, 2)
}

// A response that delivered markers, initial or incremental, is not answered again with nothing new: markers count
// only while new since the position, so the next poll from that response's position waits until something new
// arrives. A marker or an unread count change alone still brings its room back, once.
func TestClassicMarkerResponseIsNotEchoed(t *testing.T) {
	ctx, sess := platformEntryContext()
	room, target := uuid.New(), uuid.New()
	ids := MatrixIDs{Server: "fixture.test"}
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	key := "m.fully_read"
	markers := []app.SyncStateRecord{
		{Kind: "receipt", Channel: "receipt", WireType: "m.read", SenderID: &sess.ActorID, RelationID: &target,
			CreatedAt: time.Now(), Payload: json.RawMessage(`{"category":"unthreaded"}`)},
		{Kind: "fully_read", Channel: "account_data", StateKey: &key, RelationID: &target},
	}
	page := func(snapshot string, marks []app.SyncStateRecord) app.ConversationSyncPage {
		return app.ConversationSyncPage{Next: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: snapshot},
			Rooms: []app.ConversationSyncRoom{{ID: room, Markers: marks}}}
	}
	fake := &classicMarkerPage{page: page("8:8:", markers)}
	sync := &SyncRoutes{Tokens: tokens, MaxTimeout: time.Minute, Logger: zap.NewNop(), Envelopes: Envelopes{IDs: ids},
		Deliveries: slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte)}}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: sync.ConversationStrictRoutes(fake, classicMarkerIdleWakes{})})
	type joined struct {
		Ephemeral   struct{ Events []json.RawMessage }
		AccountData struct{ Events []json.RawMessage } `json:"account_data"`
	}
	pull := func(query string) (string, map[string]joined, time.Duration) {
		t.Helper()
		started := time.Now()
		w := serveWithin(t, router, httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync"+query, nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var body struct {
			Next  string `json:"next_batch"`
			Rooms struct{ Join map[string]joined }
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		return body.Next, body.Rooms.Join, time.Since(started)
	}
	idle := func(since, snapshot string, unread *app.ConversationUnread) string {
		t.Helper()
		fake.page, fake.requests = page(snapshot, nil), nil
		fake.page.Rooms[0].Unread = unread
		next, rooms, took := pull("?timeout=200&since=" + url.QueryEscape(since))
		require.NotContains(t, rooms, ids.Room(room), "nothing is new since the previous response")
		require.GreaterOrEqual(t, took, 200*time.Millisecond, "the poll waits for its timer")
		require.Len(t, fake.requests, 1)
		return next
	}
	since, rooms, _ := pull("")
	require.Len(t, rooms[ids.Room(room)].Ephemeral.Events, 1, "an initial sync carries the current markers")
	since = idle(since, "9:9:", nil)

	fake.page = page("10:10:", markers)
	since, rooms, _ = pull("?timeout=30000&since=" + url.QueryEscape(since))
	require.Len(t, rooms[ids.Room(room)].Ephemeral.Events, 1, "a marker alone brings its room")
	require.Len(t, rooms[ids.Room(room)].AccountData.Events, 1)
	since = idle(since, "11:11:", nil)

	unread := &app.ConversationUnread{Notifications: 1}
	fake.page = page("12:12:", nil)
	fake.page.Rooms[0].Unread = unread
	since, rooms, _ = pull("?timeout=30000&since=" + url.QueryEscape(since))
	require.Contains(t, rooms, ids.Room(room), "an unread count change alone brings its room once")
	since = idle(since, "13:13:", unread)

	fake.page = page("14:14:", markers[:1])
	_, rooms, _ = pull("?timeout=30000&since=" + url.QueryEscape(since))
	require.Len(t, rooms[ids.Room(room)].Ephemeral.Events, 1, "a new marker still answers at once")
}
