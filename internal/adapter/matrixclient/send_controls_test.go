package matrixclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func putControl(router http.Handler, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPut, "/_matrix/client/v3/"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer resource-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func TestDirectAccountDataAcceptsValidOwnRequestsWithoutQueueing(t *testing.T) {
	h, writer, provider, router := stateRouter()
	actor := provider.principal.EffectiveID
	owner := "user/" + url.PathEscape(h.IDs.User(actor))
	room := url.PathEscape(h.IDs.Room(uuid.New()))
	foreign := "user/" + url.PathEscape(h.IDs.User(uuid.New()))
	direct := owner + "/account_data/m.direct"

	proposed, err := json.Marshal(map[string][]string{h.IDs.User(uuid.New()): {h.IDs.Room(uuid.New())}})
	require.NoError(t, err)
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{direct, string(proposed), http.StatusOK},
		{direct, `{}`, http.StatusOK},
		{foreign + "/account_data/m.direct", `{}`, http.StatusForbidden},
		{owner + "/rooms/" + room + "/account_data/m.direct", `{}`, http.StatusNotFound},
		{owner + "/account_data/m.fully_read", `{}`, http.StatusBadRequest},
		{owner + "/account_data/im.vector.setting.breadcrumbs", `{}`, http.StatusNotFound},
		{owner + "/account_data/im.vector.web.settings", `{}`, http.StatusNotFound},
		{owner + "/account_data/m.recent_emoji", `{}`, http.StatusNotFound},
		{owner + "/account_data/org.matrix.msc3890.local_notification_settings.DEVICE", `{}`, http.StatusNotFound},
		{direct, `null`, http.StatusBadRequest},
		{direct, `[]`, http.StatusBadRequest},
		{direct, `{"user":null}`, http.StatusBadRequest},
		{direct, `{"user":[null]}`, http.StatusBadRequest},
		{direct, `{"user":"room"}`, http.StatusBadRequest},
		{direct, `{"user":[],"user":[]}`, http.StatusBadRequest},
	} {
		w := putControl(router, tc.path, tc.body)
		assert.Equal(t, tc.status, w.Code, "%s: %s", tc.path, w.Body.String())
		if tc.status == http.StatusOK {
			assert.JSONEq(t, `{}`, w.Body.String())
		}
	}
	assert.Empty(t, writer.batches, "client m.direct is accepted without entering message storage")
}

type typingPolicy struct {
	allowed bool
}

func (p *typingPolicy) TypingPolicy(context.Context, uuid.UUID) (app.NativeTypingPolicy, error) {
	return app.NativeTypingPolicy{Allowed: p.allowed, TimeoutDefault: 30 * time.Second, TimeoutMax: 120 * time.Second}, nil
}

type typingStore struct {
	sets, clears int
	until        map[string]time.Time // per device
}

func (s *typingStore) Set(_ context.Context, _, _ uuid.UUID, device string, until time.Time, _ bool) error {
	s.sets++
	if s.until == nil {
		s.until = map[string]time.Time{}
	}
	s.until[device] = until
	return nil
}

func (s *typingStore) Clear(_ context.Context, _, _ uuid.UUID, device string, _ bool) error {
	s.clears++
	delete(s.until, device)
	return nil
}

func (s *typingStore) Expiries(context.Context, uuid.UUID, uuid.UUID) (map[string]time.Time, error) {
	return s.until, nil
}

func TestTypingHTTPChecksActorShapeAndVerdict(t *testing.T) {
	h, durable, provider, router := stateRouter()
	actor := provider.principal.EffectiveID
	store, policy := &typingStore{}, &typingPolicy{allowed: true}
	h.Typing = &app.NativeTypingService{Repository: policy, Store: store}
	room := url.PathEscape(h.IDs.Room(uuid.New()))
	path := "rooms/" + room + "/typing/" + url.PathEscape(h.IDs.User(actor))
	before := time.Now()
	w := putControl(router, path, `{"typing":true,"timeout":999999}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 1, store.sets)
	require.NotEmpty(t, provider.principal.DeviceID)
	until, kept := store.until[provider.principal.DeviceID]
	require.True(t, kept, "typing is kept for the token's device")
	assert.False(t, until.Before(before.Add(120*time.Second)))
	assert.False(t, until.After(time.Now().Add(120*time.Second)))
	w = putControl(router, path, `{"typing":false}`)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, store.clears)
	assert.Empty(t, durable.batches, "typing never enters the durable carrier")
	for _, body := range []string{`{}`, `{"typing":null}`, `{"typing":true,"timeout":null}`, `{"typing":true,"timeout":0}`, `{"typing":true,"timeout":-1}`, `{"typing":true,"extra":1}`} {
		w = putControl(router, path, body)
		assert.Equal(t, http.StatusBadRequest, w.Code, body)
	}
	w = putControl(router, "rooms/"+room+"/typing/"+url.PathEscape(h.IDs.User(uuid.New())), `{"typing":true}`)
	assert.Equal(t, http.StatusForbidden, w.Code)
	policy.allowed = false
	w = putControl(router, path, `{"typing":true}`)
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Equal(t, 1, store.sets)
}

func TestEscapedSendIDsAndTransactionAreDecodedOnce(t *testing.T) {
	h, _, m, router := sendRouter()
	room := url.PathEscape(h.IDs.Room(uuid.New()))
	w := putMessage(router, room+"/send/m.room.message/"+url.PathEscape("txn/slash+plus"), `{"msgtype":"m.text","body":"hello"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Len(t, m.inputs, 1)
	assert.Equal(t, "txn/slash+plus", m.inputs[0].(app.SendMessageInput).TransactionID)
}

type matrixPreferenceFixture struct {
	values        map[string]json.RawMessage
	caller        uuid.UUID
	device        string
	reads, writes int
	writeErr      error
}

func (f *matrixPreferenceFixture) ReadMatrixPreferences(context.Context) (map[string]json.RawMessage, error) {
	f.reads++
	return f.values, nil
}

func (f *matrixPreferenceFixture) SetMatrixPreference(ctx context.Context, name string, value json.RawMessage) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	f.writes++
	f.caller = app.VerdictActor(ctx)
	identity, _ := app.MessageIdentityFrom(ctx)
	f.device = identity.DeviceID
	f.values[name] = value
	return nil
}

func (f *matrixPreferenceFixture) ReadConversationSync(_ context.Context, req app.ConversationSyncRead) (app.ConversationSyncPage, error) {
	page := app.ConversationSyncPage{}
	if req.Preferences {
		page.Preferences = f.values
	}
	return page, nil
}

func (f *matrixPreferenceFixture) ReadConversationContext(context.Context, app.RoomContextRequest) (app.RoomContextPage, error) {
	return app.RoomContextPage{}, domain.ErrNotFound
}

func TestConversationPreferencesShareAliasAndRejectAnotherActorOrDevice(t *testing.T) {
	fixture := &matrixPreferenceFixture{values: map[string]json.RawMessage{}}
	ctx, session := platformEntryContext()
	ids := MatrixIDs{Server: "example.test"}
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &SyncRoutes{Envelopes: Envelopes{IDs: ids}, Preferences: fixture, Tokens: tokens,
		MaxRequestBytes: 4096, Logger: zap.NewNop()}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: routes.ConversationStrictRoutes(fixture, nil)}, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: routes.ConversationPeekRoutes(fixture)})
	base := "/_matrix/client/v3/user/" + url.PathEscape(ids.User(session.ActorID)) + "/account_data/"
	request := func(method, path, body string, status int) string {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		require.Equal(t, status, w.Code, w.Body.String())
		return w.Body.String()
	}

	request(http.MethodPut, base+recentEmojiAlias, `{"recent_emoji":[["😀",2]]}`, http.StatusOK)
	canonical := `{"recent_emoji":[{"emoji":"😀","total":2}]}`
	assert.JSONEq(t, canonical, request(http.MethodGet, base+"m.recent_emoji", "", http.StatusOK))
	request(http.MethodPut, base+"m.recent_emoji", `{"recent_emoji":[{"emoji":"👍","total":3}]}`, http.StatusOK)
	tuple := `{"recent_emoji":[["👍",3]]}`
	assert.JSONEq(t, tuple, request(http.MethodGet, base+recentEmojiAlias, "", http.StatusOK))
	request(http.MethodPut, base+deviceSettingsPrefix+session.DeviceID, `{"is_silenced":false}`, http.StatusOK)
	assert.Equal(t, session.ActorID, fixture.caller)
	assert.Equal(t, session.DeviceID, fixture.device)
	request(http.MethodPut, base+deviceSettingsPrefix+"other", `{"is_silenced":true}`, http.StatusNotFound)
	request(http.MethodGet, base+deviceSettingsPrefix+"other", "", http.StatusNotFound)
	foreign := strings.Replace(base, url.PathEscape(ids.User(session.ActorID)), url.PathEscape(ids.User(uuid.New())), 1)
	request(http.MethodPut, foreign+"m.recent_emoji", canonical, http.StatusForbidden)
	request(http.MethodGet, foreign+"m.recent_emoji", "", http.StatusForbidden)
	assert.Equal(t, 2, fixture.reads, "foreign actor and device reads are refused before storage")
	request(http.MethodGet, base+"im.vector.web.settings", "", http.StatusNotFound)
	request(http.MethodPut, base+"im.vector.web.settings", `null`, http.StatusBadRequest)
	request(http.MethodPut, base+recentEmojiAlias, `{"recent_emoji":"😀"}`, http.StatusBadRequest)
	request(http.MethodPut, base+recentEmojiAlias, `{}`, http.StatusBadRequest)
	request(http.MethodPut, base+recentEmojiAlias, `{"recent_emoji":[["😀"]]}`, http.StatusBadRequest)
	fixture.writeErr = domain.ErrKindUnbound
	assert.JSONEq(t, `{"errcode":"M_UNKNOWN","error":"temporarily unavailable","retry_after_ms":1000}`,
		request(http.MethodPut, base+"im.vector.web.settings", `{"theme":"dark"}`, http.StatusServiceUnavailable))
	assert.Equal(t, 3, fixture.writes)

	var sync struct {
		AccountData struct {
			Events []struct {
				Type    string
				Content json.RawMessage
			}
		} `json:"account_data"`
	}
	require.NoError(t, json.Unmarshal([]byte(request(http.MethodGet, "/_matrix/client/v3/sync", "", http.StatusOK)), &sync))
	require.Len(t, sync.AccountData.Events, 4)
	assert.Equal(t, recentEmojiAlias, sync.AccountData.Events[2].Type)
	assert.JSONEq(t, tuple, string(sync.AccountData.Events[2].Content))
	assert.Equal(t, deviceSettingsPrefix+session.DeviceID, sync.AccountData.Events[3].Type)

	for _, corrupt := range []string{`{"recent_emoji":"private value"}`, `{"unrecognized":"private value"}`} {
		fixture.values["recent_emoji"] = json.RawMessage(corrupt)
		assert.JSONEq(t, `{"errcode":"M_UNKNOWN","error":"internal error"}`,
			request(http.MethodGet, base+recentEmojiAlias, "", http.StatusInternalServerError))
	}
}
