package matrixclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

func TestClassicSyncKeepsConversationsAndRequestsSelectedRooms(t *testing.T) {
	ctx, sess := platformEntryContext()
	ids := MatrixIDs{Server: "fixture.test", System: uuid.New()}
	chat, first, second := uuid.New(), uuid.New(), uuid.New()
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	reader := &classicMarkerPage{page: app.ConversationSyncPage{
		Next: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"},
	}}
	routes := &SyncRoutes{Tokens: tokens, Envelopes: Envelopes{IDs: ids}, Logger: zap.NewNop(), MaxRequestBytes: 65536,
		Deliveries: slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte)}}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: routes.ConversationStrictRoutes(reader, nil)}, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: routes.ConversationPeekRoutes(reader)})
	get := func(since string, status int, requested ...string) (string, string) {
		t.Helper()
		q := url.Values{"since": {since}, syncRoomsParam: requested}
		out := httptest.NewRecorder()
		router.ServeHTTP(out, httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync?"+q.Encode(), nil))
		require.Equal(t, status, out.Code, out.Body.String())
		var result struct {
			Next string `json:"next_batch"`
		}
		require.NoError(t, json.Unmarshal(out.Body.Bytes(), &result))
		return result.Next, out.Body.String()
	}
	reader.page.Rooms = []app.ConversationSyncRoom{{ID: chat, IsConversation: true}}
	defaultToken, _ := get("", http.StatusOK)
	require.Equal(t, []uuid.UUID{}, reader.requests[0].ConversationRooms)
	reader.page.Rooms = append(reader.page.Rooms, app.ConversationSyncRoom{ID: first}, app.ConversationSyncRoom{ID: second})
	selected, initial := get(defaultToken, http.StatusOK, ids.Room(first), ids.Room(second))
	require.ElementsMatch(t, []uuid.UUID{first, second}, reader.requests[1].ConversationRooms)
	require.Nil(t, reader.requests[1].Since, "opening a room needs its existing history")
	require.Contains(t, initial, `"limited":true`)
	next, _ := get(selected, http.StatusOK, ids.Room(second), ids.Room(first), ids.Room(first))
	require.ElementsMatch(t, []uuid.UUID{first, second}, reader.requests[2].ConversationRooms)
	require.Equal(t, &reader.page.Next, reader.requests[2].Since, "order and duplicates leave the room scope unchanged")

	reader.page.Rooms = reader.page.Rooms[:1]
	_, closed := get(next, http.StatusOK)
	require.Nil(t, reader.requests[3].Since)
	require.Contains(t, closed, `"leave":{}`)
	require.NotContains(t, closed, ids.Room(first), "closing a view does not leave the room")
	get("", http.StatusBadRequest, "!"+first.String()+":foreign.test")
	require.Len(t, reader.requests, 4, "foreign room IDs are rejected before reads")

	bearer := chi.NewRouter()
	sess.Authority = app.MessageAuthorityBearer
	Mount(bearer, RouteGroup{Authenticate: entryMiddleware(WithSession(ctx, sess)), Routes: routes.ConversationStrictRoutes(reader, nil)}, RouteGroup{Authenticate: entryMiddleware(WithSession(ctx, sess)), Routes: routes.ConversationPeekRoutes(reader)})
	for i, query := range []string{"", "?" + syncRoomsParam + "=", "?" + url.Values{syncRoomsParam: {ids.Room(first)}}.Encode()} {
		w := httptest.NewRecorder()
		bearer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync"+query, nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		if i < 2 {
			require.Equal(t, []uuid.UUID{}, reader.requests[4+i].ConversationRooms, "a Bearer client naming no room syncs its chats only")
		}
	}
	require.Equal(t, []uuid.UUID{first}, reader.requests[6].ConversationRooms, "a Bearer client adds the rooms it names")
	w := httptest.NewRecorder()
	bearer.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync?"+syncRoomsParam+"=not-a-room", nil))
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "M_INVALID_PARAM")
	require.Len(t, reader.requests, 7, "a malformed room ID is rejected before reads")
}
