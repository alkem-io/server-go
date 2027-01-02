package matrixclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

type tagStoreFixture struct {
	room     uuid.UUID
	tag      string
	edit     *app.MatrixRoomTag
	puts     int
	marked   json.RawMessage
	settings kind.PushSettings
}

func (f *tagStoreFixture) ReadMatrixPushRules(context.Context) (app.MatrixPushRules, error) {
	return app.MatrixPushRules{Settings: f.settings}, nil
}

func (f *tagStoreFixture) UpdateMatrixPushSettings(_ context.Context, change func(*kind.PushSettings) error) error {
	settings := f.settings
	settings.Content = slices.Clone(settings.Content)
	if err := change(&settings); err != nil {
		return err
	}
	f.settings = settings
	f.puts++
	return nil
}

func (*tagStoreFixture) ReadMatrixRoomTags(context.Context, uuid.UUID) (json.RawMessage, error) {
	return nil, domain.ErrForbidden
}

func (f *tagStoreFixture) SetMatrixRoomTag(_ context.Context, room uuid.UUID, tag string, value *app.MatrixRoomTag) error {
	f.room, f.tag, f.edit = room, tag, value
	f.puts++
	return nil
}

func (f *tagStoreFixture) ReadMatrixMarkedUnread(context.Context, uuid.UUID) (json.RawMessage, error) {
	return f.marked, nil
}

func (f *tagStoreFixture) SetMatrixMarkedUnread(_ context.Context, room uuid.UUID, value json.RawMessage) error {
	f.room, f.marked = room, value
	f.puts++
	return nil
}

// m.marked_unread is served at its room account data path for the account owner only: absent until set, then the
// stored content as written.
func TestMatrixMarkedUnreadRoomAccountData(t *testing.T) {
	ctx, session := platformEntryContext()
	ids := MatrixIDs{Server: "fixture.test"}
	room := uuid.New()
	store := &tagStoreFixture{}
	routes := &SyncRoutes{RoomTags: store, MaxRequestBytes: 64, Logger: zap.NewNop(), Envelopes: Envelopes{IDs: ids}}
	r := chi.NewRouter()
	Mount(r, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: routes.roomTagRoutes})
	request := func(method, user, room, body string, status int) string {
		t.Helper()
		out := httptest.NewRecorder()
		path := "/_matrix/client/v3/user/" + url.PathEscape(user) + "/rooms/" + url.PathEscape(room) + "/account_data/m.marked_unread"
		r.ServeHTTP(out, httptest.NewRequest(method, path, strings.NewReader(body)))
		require.Equal(t, status, out.Code, out.Body.String())
		return out.Body.String()
	}
	owner := ids.User(session.ActorID)
	require.Contains(t, request(http.MethodGet, owner, ids.Room(room), "", http.StatusNotFound), "M_NOT_FOUND", "absent until set")
	require.Contains(t, request(http.MethodPut, ids.User(uuid.New()), ids.Room(room), `{"unread":true}`, http.StatusForbidden), "M_FORBIDDEN")
	require.Contains(t, request(http.MethodPut, owner, "!malformed:fixture.test", `{"unread":true}`, http.StatusBadRequest), "M_INVALID_PARAM")
	require.Contains(t, request(http.MethodPut, owner, ids.Room(room), strings.Repeat(" ", 65), http.StatusRequestEntityTooLarge), "M_TOO_LARGE")
	require.Zero(t, store.puts)

	require.JSONEq(t, `{}`, request(http.MethodPut, owner, ids.Room(room), `{"unread":true}`, http.StatusOK))
	require.Equal(t, room, store.room)
	require.JSONEq(t, `{"unread":true}`, request(http.MethodGet, owner, ids.Room(room), "", http.StatusOK))
}

func TestMatrixRoomTagsRejectMalformedPrematureWrites(t *testing.T) {
	ctx, session := platformEntryContext()
	ids := MatrixIDs{Server: "fixture.test"}
	room := uuid.New()
	store := &tagStoreFixture{}
	routes := &SyncRoutes{RoomTags: store, MaxRequestBytes: 64, Logger: zap.NewNop(), Envelopes: Envelopes{IDs: ids}}
	r := chi.NewRouter()
	Mount(r, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: routes.roomTagRoutes})
	prefix := "/_matrix/client/v3/user/" + url.PathEscape(ids.User(session.ActorID)) + "/rooms/"
	request := func(method, room, suffix, body string, status int, code string) {
		t.Helper()
		out := httptest.NewRecorder()
		r.ServeHTTP(out, httptest.NewRequest(method, prefix+url.PathEscape(room)+"/tags"+suffix, strings.NewReader(body)))
		require.Equal(t, status, out.Code, out.Body.String())
		if code != "" {
			var response map[string]string
			require.NoError(t, json.Unmarshal(out.Body.Bytes(), &response))
			require.Equal(t, code, response["errcode"])
		}
	}
	request(http.MethodGet, ids.Room(room), "", "", http.StatusForbidden, "M_FORBIDDEN")
	request(http.MethodPut, "!malformed:fixture.test", "/custom", "{}", http.StatusBadRequest, "M_INVALID_PARAM")
	request(http.MethodPut, ids.Room(room), "/"+strings.Repeat("d", 256), "{}", http.StatusBadRequest, "M_INVALID_PARAM")
	request(http.MethodPut, ids.Room(room), "/custom", strings.Repeat(" ", 65), http.StatusRequestEntityTooLarge, "M_TOO_LARGE")
	request(http.MethodPut, ids.Room(room), "/custom", `{"ranking":0.25}`, http.StatusBadRequest, "M_BAD_JSON")
	request(http.MethodPut, ids.Room(room), "/custom", `{"order":null}`, http.StatusBadRequest, "M_INVALID_PARAM")
	// Core's own tags are push rules, written only through the push rule routes (#453).
	request(http.MethodPut, ids.Room(room), "/"+app.MatrixMutedTag, `{}`, http.StatusBadRequest, "M_INVALID_PARAM")
	request(http.MethodDelete, ids.Room(room), "/"+app.MatrixRoomRuleTag, "", http.StatusBadRequest, "M_INVALID_PARAM")
	require.Zero(t, store.puts)

	request(http.MethodPut, ids.Room(room), "/u.custom", `{"order":0}`, http.StatusOK, "")
	require.Equal(t, room, store.room)
	require.Equal(t, "u.custom", store.tag)
	require.NotNil(t, store.edit)
	require.Equal(t, new(float64(0)), store.edit.Order)
	request(http.MethodDelete, ids.Room(room), "/u.custom", "", http.StatusOK, "")
	require.Equal(t, 2, store.puts)
	require.Nil(t, store.edit)
}

// A change to a room's tags or marked-unread flag alone returns a waiting classic sync, as room account data.
func TestClassicSyncReturnsARoomAccountDataOnlyChangeBeforeTimeout(t *testing.T) {
	ctx, _ := platformEntryContext()
	ids := MatrixIDs{Server: "fixture.test"}
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	room := uuid.New()
	reader := &classicMarkerPage{page: app.ConversationSyncPage{
		Next: app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "1:1:"},
		Rooms: []app.ConversationSyncRoom{{ID: room, TagData: json.RawMessage(`{"tags":{"m.favourite":{}}}`),
			MarkedUnread: json.RawMessage(`{"unread":true}`)}},
	}}
	routes := &SyncRoutes{RoomTags: &tagStoreFixture{}, Deliveries: slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte)},
		Tokens: tokens, MaxTimeout: time.Millisecond, MaxRequestBytes: 8192, Logger: zap.NewNop(), Envelopes: Envelopes{IDs: ids}}
	r := chi.NewRouter()
	Mount(r, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: routes.ConversationStrictRoutes(reader, classicMarkerIdleWakes{})}, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: routes.ConversationPeekRoutes(reader)})
	pull := func(since string, reads int) (string, []json.RawMessage) {
		t.Helper()
		reader.requests = nil
		out := httptest.NewRecorder()
		r.ServeHTTP(out, httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync?timeout=30000&since="+url.QueryEscape(since), nil))
		require.Equal(t, http.StatusOK, out.Code, out.Body.String())
		require.Len(t, reader.requests, reads)
		require.True(t, reader.requests[0].RoomTags)
		var response struct {
			Next  string `json:"next_batch"`
			Rooms struct {
				Join map[string]struct {
					Tags struct{ Events []json.RawMessage } `json:"account_data"`
				}
			}
		}
		require.NoError(t, json.Unmarshal(out.Body.Bytes(), &response))
		return response.Next, response.Rooms.Join[ids.Room(room)].Tags.Events
	}
	since, first := pull("", 1)
	require.Len(t, first, 2)
	require.JSONEq(t, `{"type":"m.tag","content":{"tags":{"m.favourite":{}}}}`, string(first[0]))
	require.JSONEq(t, `{"type":"m.marked_unread","content":{"unread":true}}`, string(first[1]))
	since, unchanged := pull(since, 1) // the timer answers from the read that found nothing
	require.Empty(t, unchanged, "unchanged private room account data waits and is not replayed")
	reader.page.Rooms[0].TagData = json.RawMessage(`{"tags":{}}`)
	since, changed := pull(since, 1)
	require.Len(t, changed, 1)
	require.JSONEq(t, `{"type":"m.tag","content":{"tags":{}}}`, string(changed[0]))
	reader.page.Rooms[0].MarkedUnread = json.RawMessage(`{"unread":false}`)
	_, changed = pull(since, 1)
	require.Len(t, changed, 1, "a marked-unread change alone returns")
	require.JSONEq(t, `{"type":"m.marked_unread","content":{"unread":false}}`, string(changed[0]))
}
