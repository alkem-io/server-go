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

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type fakeClassic struct {
	page       app.RoomMessagesPage
	pageErr    error
	gotPage    app.RoomMessagesRequest
	data       app.SyncStateRecord
	dataErr    error
	gotData    app.AccountDataQuery
	context    app.RoomContextPage
	contextErr error
	gotContext app.RoomContextRequest
	state      app.RoomStateView
	stateErr   error
	gotRoom    uuid.UUID
	threads    app.ConversationEventPage
	threadsErr error
	gotThreads app.ConversationThreadRead
	relations  app.ConversationEventPage
	relErr     error
	gotRel     app.ConversationRelationRead
}

// systemActor stands in for the core service actor cmd/core resolves at startup.
var systemActor = uuid.MustParse("5e5e5e5e-0000-4000-8000-000000000001")

func (f *fakeClassic) AccountData(_ context.Context, q app.AccountDataQuery) (app.SyncStateRecord, error) {
	f.gotData = q
	return f.data, f.dataErr
}

func (f *fakeClassic) RoomState(_ context.Context, _, room uuid.UUID) (app.RoomStateView, error) {
	f.gotRoom = room
	return f.state, f.stateErr
}

func (f *fakeClassic) ReadConversationRelations(_ context.Context, req app.ConversationRelationRead) (app.ConversationEventPage, error) {
	f.gotRel = req
	return f.relations, f.relErr
}

func (f *fakeClassic) ReadConversationThreads(_ context.Context, req app.ConversationThreadRead) (app.ConversationEventPage, error) {
	f.gotThreads = req
	return f.threads, f.threadsErr
}

func (f *fakeClassic) RoomContext(_ context.Context, req app.RoomContextRequest) (app.RoomContextPage, error) {
	f.gotContext = req
	return f.context, f.contextErr
}

func (f *fakeClassic) RoomMessages(_ context.Context, req app.RoomMessagesRequest) (app.RoomMessagesPage, error) {
	f.gotPage = req
	return f.page, f.pageErr
}

func syncServer(t *testing.T, sync *fakeClassic, sess Session) (*SyncRoutes, http.Handler) {
	tokens, err := NewSyncTokens([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	routes := &SyncRoutes{Sync: sync, ThreadReads: sync, Tokens: tokens,
		Envelopes: Envelopes{IDs: MatrixIDs{Server: "test", System: systemActor}},
		Logger:    zap.NewNop()}
	r := chi.NewRouter()
	verified := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(WithSession(r.Context(), sess)))
		})
	}
	Mount(r, RouteGroup{Authenticate: verified, Routes: routes.Strict}, RouteGroup{Authenticate: verified, Routes: routes.Peek})
	return routes, r
}

func call(t *testing.T, h http.Handler, target string) (int, map[string]any) {
	rec := callRaw(t, h, target)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return rec.Code, out
}

func callRaw(t *testing.T, h http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func TestClassicBearerFilterBelongsToThePathOwner(t *testing.T) {
	auth, provider := newAuthFixture()
	ids := MatrixIDs{Server: "example.test"}
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &SyncRoutes{Envelopes: Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop()}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: auth.Middleware, Routes: routes.Conversations(&matrixPreferenceFixture{}, nil)})
	path := func(actor uuid.UUID) string {
		return "/_matrix/client/v3/user/" + url.PathEscape(ids.User(actor)) + "/filter"
	}
	request := func(method, path, body string, status int) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer fixture")
		router.ServeHTTP(w, r)
		require.Equal(t, status, w.Code, w.Body.String())
		var out map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}
	const filterBody = `{"room":{"timeline":{"limit":20},"state":{"lazy_load_members":true}}}`
	owner := path(provider.principal.EffectiveID)
	created := request(http.MethodPost, owner, filterBody, http.StatusOK)
	id := created["filter_id"].(string)
	filter := request(http.MethodGet, owner+"/"+url.PathEscape(id), "", http.StatusOK)
	assert.Equal(t, float64(20), at(filter, "room", "timeline", "limit"))
	assert.True(t, at(filter, "room", "state", "lazy_load_members").(bool))
	request(http.MethodGet, "/_matrix/client/v3/sync?filter="+url.QueryEscape(id), "", http.StatusOK)
	defaults := request(http.MethodPost, owner, "{}", http.StatusOK)["filter_id"].(string)
	filter = request(http.MethodGet, owner+"/"+url.PathEscape(defaults), "", http.StatusOK)
	assert.Equal(t, float64(10), at(filter, "room", "timeline", "limit"))
	assert.Equal(t, false, at(filter, "room", "timeline", "unread_thread_notifications"))
	assert.Equal(t, false, at(filter, "room", "state", "lazy_load_members"))
	assert.Equal(t, "M_BAD_JSON", request(http.MethodPost, owner, `{"room":`, http.StatusBadRequest)["errcode"])
	assert.Equal(t, "M_INVALID_PARAM", request(http.MethodPost, owner, `{"room":{"timeline":{"limit":-1}}}`, http.StatusBadRequest)["errcode"])

	other := path(uuid.New())
	assert.NotContains(t, request(http.MethodPost, other, filterBody, http.StatusForbidden), "filter_id")
	assert.NotContains(t, request(http.MethodGet, other+"/"+url.PathEscape(id), "", http.StatusForbidden), "room")
}

func at(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			v = v.(map[string]any)[k]
		case int:
			v = v.([]any)[k]
		}
	}
	return v
}

// Classic renders the app's delivery as the captured wire shape — thread relations and bundles, receipts with
// thread IDs, fully-read, counts and own leaves — and binds every token to its session.
func TestSyncRecordsCategoriesAndMalformedData(t *testing.T) {
	actor, target := uuid.New(), uuid.New()
	r := eventRender{Envelopes: Envelopes{IDs: MatrixIDs{Server: "test"}}}
	a, tgt := r.IDs.User(actor), Event(target)
	receipt := func(category string) app.SyncStateRecord {
		return app.SyncStateRecord{Channel: "receipt", WireType: "m.read.private", OwnerActorID: &actor, RelationID: &target,
			Payload: json.RawMessage(`{"category":"` + category + `"}`)}
	}
	ev, err := r.receipts([]app.SyncStateRecord{receipt("main")})
	require.NoError(t, err)
	assert.Equal(t, "main", at(ev, "content", tgt, "m.read.private", a, "thread_id"))
	ev, err = r.receipts([]app.SyncStateRecord{receipt("unthreaded")})
	require.NoError(t, err)
	assert.NotContains(t, at(ev, "content", tgt, "m.read.private", a), "thread_id")
	root := uuid.New()
	ev, err = r.receipts([]app.SyncStateRecord{receipt("root:" + root.String())})
	require.NoError(t, err)
	assert.Equal(t, Event(root), at(ev, "content", tgt, "m.read.private", a, "thread_id"))
	for _, bad := range []string{"sideways", "root:nope", "root:" + strings.ToUpper(root.String())} {
		_, err = r.receipts([]app.SyncStateRecord{receipt(bad)})
		assert.Error(t, err, bad)
	}
	ev, err = r.receipts(nil)
	require.NoError(t, err)
	assert.Nil(t, ev, "no receipts, no event")
}

// Account data is read only for the verified actor; values render as stored (fully_read as its
// target), absent data is M_NOT_FOUND, and an unreadable room answers like an unknown one.
func TestAccountDataRoutesReadOnlyOwnData(t *testing.T) {
	viewer, room, target := uuid.New(), uuid.New(), uuid.New()
	sync := &fakeClassic{}
	routes, h := syncServer(t, sync, Session{ActorID: viewer, DeviceID: "DEV", Authority: app.MessageAuthorityBearer})
	me := url.PathEscape(routes.IDs.User(viewer))

	direct := "m.direct"
	sync.data = app.SyncStateRecord{Kind: "direct", StateKey: &direct, Payload: json.RawMessage(`{"value":{"@x:test":["!r:test"]}}`)}
	code, body := call(t, h, "/_matrix/client/v3/user/"+me+"/account_data/m.direct")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, map[string]any{"@x:test": []any{"!r:test"}}, body)
	assert.Equal(t, app.AccountDataQuery{Actor: viewer, WireType: "m.direct"}, sync.gotData)

	fullyRead := "m.fully_read"
	sync.data = app.SyncStateRecord{Kind: "fully_read", StateKey: &fullyRead, RelationID: &target, Payload: json.RawMessage(`{}`)}
	code, body = call(t, h, "/_matrix/client/v3/user/"+me+"/rooms/"+url.PathEscape(routes.IDs.Room(room))+"/account_data/m.fully_read")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, map[string]any{"event_id": Event(target)}, body)
	require.NotNil(t, sync.gotData.Room)
	assert.Equal(t, room, *sync.gotData.Room)

	code, body = call(t, h, "/_matrix/client/v3/user/"+url.PathEscape(routes.IDs.User(uuid.New()))+"/account_data/m.direct")
	assert.Equal(t, http.StatusForbidden, code, "another user's data")
	assert.Equal(t, "M_FORBIDDEN", body["errcode"])
	code, _ = call(t, h, "/_matrix/client/v3/user/"+me+"/rooms/"+url.PathEscape("!"+room.String()+":evil.test")+"/account_data/m.fully_read")
	assert.Equal(t, http.StatusNotFound, code)

	sync.dataErr = fmt.Errorf("read: %w", domain.ErrNotFound)
	code, body = call(t, h, "/_matrix/client/v3/user/"+me+"/account_data/m.tags")
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "M_NOT_FOUND", body["errcode"])
	sync.dataErr = fmt.Errorf("read: %w", domain.ErrForbidden)
	code, _ = call(t, h, "/_matrix/client/v3/user/"+me+"/rooms/"+url.PathEscape(routes.IDs.Room(room))+"/account_data/m.fully_read")
	assert.Equal(t, http.StatusForbidden, code)
	sync.dataErr = fmt.Errorf("db down")
	code, _ = call(t, h, "/_matrix/client/v3/user/"+me+"/account_data/m.direct")
	assert.Equal(t, http.StatusInternalServerError, code)
}

// A typing-only entry carries m.typing (an empty list when typing stopped) and no summary, so it never
// overwrites the room's member counts or heroes.
func TestStoredTicksRenderAsDeclaredAccountData(t *testing.T) {
	scope := uuid.New()
	kind := "inbox"
	rec := app.SyncStateRecord{Kind: "tick", State: "tick", Channel: "account_data", WireType: "io.alkemio.inbox", StateKey: &kind,
		Payload: json.RawMessage(`{"kind":"inbox","scope":"` + scope.String() + `","version":42,"refs":{"actors":[],"subjects":[]}}`)}
	got, err := accountData(rec)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"type": "io.alkemio.inbox", "content": map[string]any{"kind": "inbox", "scope": scope, "version": int64(42)}}, got)
	rec.Payload = json.RawMessage(`{"kind":`)
	_, err = accountData(rec)
	assert.Error(t, err, "a malformed tick fails the render")
}

// resetGuard is a platform_session entry's guard: a lost baseline is a protocol reset, never a fence.
