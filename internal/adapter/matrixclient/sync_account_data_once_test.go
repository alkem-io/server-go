package matrixclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

// everyGlobalType is the global account data of a reader with one direct chat, the push rules and these preferences.
var everyGlobalType = []string{directAccountDataType, pushRulesType, "io.alkemio.chat.presence", "io.alkemio.chat_folders",
	"m.recent_emoji", recentEmojiAlias}

func storedPreferences() map[string]json.RawMessage {
	preferences := chatFolders(showOnline(true))
	preferences["recent_emoji"] = json.RawMessage(`{"recent_emoji":[{"emoji":"👍","total":2}]}`)
	return preferences
}

func accountDataTypes(t *testing.T, events json.RawMessage) []string {
	t.Helper()
	var list []struct{ Type string }
	require.NoError(t, json.Unmarshal(events, &list))
	types := make([]string, 0, len(list))
	for _, event := range list {
		types = append(types, event.Type)
	}
	return types
}

func putGlobalAccountData(t *testing.T, router http.Handler, ids MatrixIDs, actor uuid.UUID, typ, content string) {
	t.Helper()
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPut,
		"/_matrix/client/v3/user/"+url.PathEscape(ids.User(actor))+"/account_data/"+typ, strings.NewReader(content)))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// A first classic sync carries every global account data event, the next one with nothing changed none, and a
// preference PUT or a direct chat joined or left only its own event, once. full_state and a reset position send all.
func TestClassicSyncSendsEachGlobalAccountDataEventOnce(t *testing.T) {
	ctx, session := platformEntryContext()
	ids := MatrixIDs{Server: "fixture.test"}
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	store := &matrixPreferenceFixture{values: storedPreferences()}
	reader := &classicPreferencePage{page: app.ConversationSyncPage{
		Next:  app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"},
		Rooms: []app.ConversationSyncRoom{{ID: uuid.New(), DirectPeer: uuid.New()}}, Preferences: store.values, PushRules: &app.MatrixPushRules{},
	}}
	routes := &SyncRoutes{Envelopes: Envelopes{IDs: ids}, Preferences: store, Tokens: tokens, MaxRequestBytes: 4096, Logger: zap.NewNop()}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: routes.ConversationStrictRoutes(reader, nil)})
	since := ""
	next := func(query string) []string {
		t.Helper()
		w := callRaw(t, router, "/_matrix/client/v3/sync?since="+url.QueryEscape(since)+query)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var body struct {
			Next        string `json:"next_batch"`
			AccountData struct {
				Events json.RawMessage `json:"events"`
			} `json:"account_data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		since = body.Next
		return accountDataTypes(t, body.AccountData.Events)
	}

	require.ElementsMatch(t, everyGlobalType, next(""), "a first sync carries every event")
	require.Empty(t, next(""), "nothing changed")
	putGlobalAccountData(t, router, ids, session.ActorID, "io.alkemio.chat.presence", `{"show_online":false}`)
	require.Equal(t, []string{"io.alkemio.chat.presence"}, next(""))
	require.Empty(t, next(""))
	putGlobalAccountData(t, router, ids, session.ActorID, "io.alkemio.chat.presence", `{"show_online":false}`)
	require.Empty(t, next(""), "the same content stored again changes nothing")
	reader.page.Rooms = append(reader.page.Rooms, app.ConversationSyncRoom{ID: uuid.New(), DirectPeer: uuid.New()})
	require.Equal(t, []string{directAccountDataType}, next(""), "a new direct chat")
	require.Empty(t, next(""))
	reader.page.Rooms = reader.page.Rooms[:1]
	require.Equal(t, []string{directAccountDataType}, next(""), "a direct chat left")
	require.Empty(t, next(""))
	require.ElementsMatch(t, everyGlobalType, next("&full_state=true"))
	since = "unknown"
	require.ElementsMatch(t, everyGlobalType, next(""), "a reset position")
}

// The same holds for the Simplified Sliding Sync account_data extension; a request without it gets none, and the
// extension enabled again sends every event.
func TestSlidingSyncSendsEachGlobalAccountDataEventOnce(t *testing.T) {
	ctx, session := platformEntryContext()
	ids := MatrixIDs{Server: "fixture.test", System: uuid.New()}
	reader := &slidingReaderFixture{viewer: session.ActorID, preferences: storedPreferences(), pushRules: &app.MatrixPushRules{},
		rooms: []app.ConversationSyncRoom{{ID: uuid.New(), DirectPeer: uuid.New(), IsConversation: true}},
		page:  app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "8:8:"}}
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &SyncRoutes{Envelopes: Envelopes{IDs: ids}, Preferences: &matrixPreferenceFixture{values: reader.preferences},
		Tokens: tokens, Logger: zap.NewNop(), MaxRequestBytes: 65536, Deliveries: slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte)}}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: routes.ConversationStrictRoutes(reader, nil)},
		RouteGroup{Authenticate: entryMiddleware(ctx), Routes: func(r chi.Router) { routes.Sliding(r, reader, nil, nil) }})
	pos := ""
	post := func(body string) slidingTestReply {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/_matrix/client"+slidingSyncPath+"?pos="+url.QueryEscape(pos), strings.NewReader(body)))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var reply slidingTestReply
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reply))
		pos = reply.Pos
		return reply
	}
	next := func() []string {
		t.Helper()
		var data struct {
			Global json.RawMessage `json:"global"`
		}
		require.NoError(t, json.Unmarshal(post(`{"extensions":{"account_data":{"enabled":true}}}`).Extensions["account_data"], &data))
		return accountDataTypes(t, data.Global)
	}

	require.ElementsMatch(t, everyGlobalType, next(), "a first request carries every event")
	require.Empty(t, next(), "nothing changed")
	putGlobalAccountData(t, router, ids, session.ActorID, "io.alkemio.chat.presence", `{"show_online":false}`)
	require.Equal(t, []string{"io.alkemio.chat.presence"}, next())
	require.Empty(t, next())
	reader.rooms = append(reader.rooms, app.ConversationSyncRoom{ID: uuid.New(), DirectPeer: uuid.New(), IsConversation: true})
	require.Equal(t, []string{directAccountDataType}, next(), "a new direct chat")
	require.Empty(t, next())
	reader.rooms = reader.rooms[:1]
	require.Equal(t, []string{directAccountDataType}, next(), "a direct chat left")
	require.Empty(t, next())
	require.NotContains(t, post(`{}`).Extensions, "account_data")
	require.ElementsMatch(t, everyGlobalType, next(), "the extension enabled again")
	pos = ""
	require.ElementsMatch(t, everyGlobalType, next(), "a request without a position")
}
