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
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type tagStoreFixture struct {
	room uuid.UUID
	tag  string
	edit *app.MatrixRoomTag
	puts int
}

func (*tagStoreFixture) ReadMatrixMutedRooms(context.Context) ([]uuid.UUID, error) {
	return nil, nil
}

func (*tagStoreFixture) ReadMatrixRoomTags(context.Context, uuid.UUID) (json.RawMessage, error) {
	return nil, domain.ErrForbidden
}

func (f *tagStoreFixture) SetMatrixRoomTag(_ context.Context, room uuid.UUID, tag string, value *app.MatrixRoomTag) error {
	f.room, f.tag, f.edit = room, tag, value
	f.puts++
	return nil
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

func TestClassicSyncReturnsATagOnlyChangeBeforeTimeout(t *testing.T) {
	ctx, _ := platformEntryContext()
	ids := MatrixIDs{Server: "fixture.test"}
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	room := uuid.New()
	reader := &classicMarkerPage{page: app.ConversationSyncPage{
		Next:  app.ConversationSnapshot{SystemIdentifier: 1, Timeline: 1, Snapshot: "1:1:"},
		Rooms: []app.ConversationSyncRoom{{ID: room, TagData: json.RawMessage(`{"tags":{"m.favourite":{}}}`)}},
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
	require.Len(t, first, 1)
	require.JSONEq(t, `{"type":"m.tag","content":{"tags":{"m.favourite":{}}}}`, string(first[0]))
	since, unchanged := pull(since, 1) // the timer answers from the read that found nothing
	require.Empty(t, unchanged, "an unchanged private tag waits and is not replayed")
	reader.page.Rooms[0].TagData = json.RawMessage(`{"tags":{}}`)
	_, changed := pull(since, 1)
	require.Len(t, changed, 1)
	require.JSONEq(t, `{"type":"m.tag","content":{"tags":{}}}`, string(changed[0]))
}
