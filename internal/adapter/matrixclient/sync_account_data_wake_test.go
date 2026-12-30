package matrixclient

import (
	"context"
	"encoding/json"
	"fmt"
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

// classicPreferencePage serves one fixed page and runs afterRead once, after the next read.
type classicPreferencePage struct {
	page      app.ConversationSyncPage
	reads     int
	afterRead func()
}

func (f *classicPreferencePage) ReadConversationSync(context.Context, app.ConversationSyncRead) (app.ConversationSyncPage, error) {
	f.reads++
	if next := f.afterRead; next != nil {
		f.afterRead = nil
		defer next()
	}
	return f.page, nil
}

func (*classicPreferencePage) ReadConversationContext(context.Context, app.RoomContextRequest) (app.RoomContextPage, error) {
	return app.RoomContextPage{}, nil
}

// chatFolders is a stored chat folders preference, delivered beside the others.
func chatFolders(preferences map[string]json.RawMessage) map[string]json.RawMessage {
	preferences["chat_folders"] = json.RawMessage(`{"version":1,"folders":[{"id":"all","kind":"all","position":0,"is_hidden":false,"shows_unread_count":true}]}`)
	return preferences
}

func showOnline(show bool) map[string]json.RawMessage {
	return map[string]json.RawMessage{"chat_presence": json.RawMessage(fmt.Sprintf(`{"show_online":%t}`, show))}
}

// toggleShowOnline stores a new chat_presence preference after the poll's first read and wakes the poll, as any later
// commit hint does while a long poll waits; the PUT itself sends none. The page already returned keeps its own map.
func toggleShowOnline(stored *map[string]json.RawMessage, wakes slidingTestWake, show bool) func() {
	return func() {
		*stored = showOnline(show)
		select {
		case wakes <- true:
		default: // a pending hint already covers this one
		}
	}
}

// serveWithin fails unless the request answers well inside its one-minute long-poll timeout.
func serveWithin(t *testing.T, router http.Handler, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		router.ServeHTTP(w, r.WithContext(ctx))
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cancel()
		<-done
		t.Fatal("the waiting sync did not return after its account data changed")
	}
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	return w
}

// A show-online toggle, on or off, releases a waiting classic sync with the new account data instead of leaving it
// to its timeout: the client's switch waits for exactly that echo.
func TestClassicSyncReturnsChangedAccountDataWhileWaiting(t *testing.T) {
	ctx, _ := platformEntryContext()
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	reader := &classicPreferencePage{page: app.ConversationSyncPage{
		Next: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}, Preferences: showOnline(true),
	}}
	wakes := make(slidingTestWake, 1)
	sync := &SyncRoutes{Tokens: tokens, MaxTimeout: time.Minute, Logger: zap.NewNop(), Envelopes: Envelopes{IDs: MatrixIDs{Server: "fixture.test"}}}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: sync.ConversationStrictRoutes(reader, wakes)})
	get := func(since string) string {
		t.Helper()
		w := serveWithin(t, router, httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync?timeout=60000&since="+url.QueryEscape(since), nil))
		var body struct {
			Next        string `json:"next_batch"`
			AccountData struct {
				Events []struct {
					Type    string          `json:"type"`
					Content json.RawMessage `json:"content"`
				} `json:"events"`
			} `json:"account_data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		found := false
		for _, event := range body.AccountData.Events {
			if event.Type == "io.alkemio.chat.presence" {
				found = true
				require.JSONEq(t, string(reader.page.Preferences["chat_presence"]), string(event.Content))
			}
		}
		require.True(t, found, "the response carries the show-online account data")
		return body.Next
	}

	since := get("")
	for _, show := range []bool{false, true} {
		reader.reads = 0
		reader.afterRead = toggleShowOnline(&reader.page.Preferences, wakes, show)
		since = get(since)
		require.Equal(t, 2, reader.reads, "the wake re-read the changed account data and returned it")
	}

	wakes <- true
	unchanged, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet,
		"/_matrix/client/v3/sync?timeout=60000&since="+url.QueryEscape(since), nil).WithContext(unchanged))
	require.ErrorIs(t, unchanged.Err(), context.DeadlineExceeded, "a wake without a change keeps waiting")
}

// The same toggle releases a waiting Simplified Sliding Sync poll that carries the account_data extension.
func TestSlidingSyncReturnsChangedAccountDataWhileWaiting(t *testing.T) {
	ctx, sess := platformEntryContext()
	room := uuid.New()
	ids := MatrixIDs{Server: "fixture.test", System: uuid.New()}
	reader := &slidingReaderFixture{viewer: sess.ActorID, rooms: []app.ConversationSyncRoom{{ID: room}}, preferences: showOnline(true),
		page: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}}
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	wakes := make(slidingTestWake, 1)
	routes := &SyncRoutes{Envelopes: Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop(), MaxRequestBytes: 65536,
		MaxTimeout: time.Minute, Deliveries: slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte)}}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: func(r chi.Router) { routes.Sliding(r, reader, wakes, nil) }})
	body := fmt.Sprintf(`{"room_subscriptions":{%q:{}},"extensions":{"account_data":{"enabled":true}}}`, ids.Room(room))
	post := func(query string) slidingTestReply {
		t.Helper()
		w := serveWithin(t, router, httptest.NewRequest(http.MethodPost, "/_matrix/client"+slidingSyncPath+query, strings.NewReader(body)))
		var response slidingTestReply
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		return response
	}

	pos := post("").Pos
	for _, show := range []bool{false, true} {
		reader.afterRead = toggleShowOnline(&reader.preferences, wakes, show)
		changed := post("?timeout=60000&pos=" + url.QueryEscape(pos))
		require.Contains(t, string(changed.Extensions["account_data"]), fmt.Sprintf(`{"show_online":%t}`, show))
		pos = changed.Pos
	}
}
