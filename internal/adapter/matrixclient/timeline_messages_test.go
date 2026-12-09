package matrixclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// /messages pages one room from an actor- and room-bound timestamp cursor, renders senders' members,
// and distinguishes absent from refused rooms.
func TestRoomMessagesPagesBoundTokens(t *testing.T) {
	viewer, other, room := uuid.New(), uuid.New(), uuid.New()
	m1 := uuid.New()
	sync := &fakeClassic{page: app.RoomMessagesPage{
		Events: []app.MessageView{{Original: app.MessageRecord{ID: m1, Kind: "text", SenderID: &other,
			OriginServerTS: time.Now(), Payload: json.RawMessage(`{"body":"hi"}`)}}},
		Next:     "1720000000038",
		Members:  app.RoomMembership{RoomID: room, Members: []app.RoomMember{{ActorID: other, Membership: "join"}}},
		Profiles: map[uuid.UUID]app.SyncProfile{other: {DisplayName: "O"}},
	}}
	sess := Session{ActorID: viewer, DeviceID: "DEV", Authority: app.MessageAuthorityBearer}
	routes, h := syncServer(t, sync, sess)
	path := "/_matrix/client/v3/rooms/" + url.PathEscape(routes.IDs.Room(room)) + "/messages"

	from, err := routes.Tokens.SealBackfill(viewer, room, "1720000000042")

	require.NoError(t, err)
	code, body := call(t, h, path+"?dir=b&limit=5&from="+url.QueryEscape(from))
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, app.RoomMessagesRequest{Actor: viewer, Room: room, Cursor: "1720000000042", Limit: 5}, sync.gotPage)
	assert.Equal(t, Event(m1), at(body, "chunk", 0, "event_id"))
	assert.Equal(t, routes.IDs.User(other), at(body, "state", 0, "state_key"))
	assert.Equal(t, "O", at(body, "state", 0, "content", "displayname"))
	assert.Equal(t, from, body["start"])
	next, err := routes.Tokens.OpenBackfill(viewer, room, body["end"].(string))
	require.NoError(t, err)
	assert.Equal(t, "1720000000038", next, "end continues where the page stopped")

	code, _ = call(t, h, path+"?dir=f&from="+url.QueryEscape(from))
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, app.RoomMessagesRequest{Actor: viewer, Room: room, Cursor: "1720000000042", Limit: 10, Forward: true}, sync.gotPage)

	pos, err := routes.Tokens.seal(tokenConversationSnapshot, app.ConversationSnapshot{Snapshot: "100:105:101"})
	require.NoError(t, err)
	code, body = call(t, h, path+"?from="+url.QueryEscape(pos))
	require.Equal(t, http.StatusBadRequest, code)
	assert.Equal(t, "M_INVALID_PARAM", body["errcode"], "a sync token has no room pagination boundary")

	elsewhere, err := routes.Tokens.SealBackfill(viewer, uuid.New(), "c")

	require.NoError(t, err)
	foreign, err := routes.Tokens.SealBackfill(other, room, "c")
	require.NoError(t, err)
	for _, bad := range []string{"?from=" + url.QueryEscape(elsewhere), "?from=" + url.QueryEscape(foreign), "?dir=up", "?limit=-1"} {
		_, body := call(t, h, path+bad)
		assert.Equal(t, "M_INVALID_PARAM", body["errcode"], bad)
	}

	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrForbidden, http.StatusForbidden, "M_FORBIDDEN"},
		{domain.ErrNotFound, http.StatusNotFound, "M_NOT_FOUND"},
	} {
		sync.pageErr = fmt.Errorf("read: %w", test.err)
		code, body := call(t, h, path)
		assert.Equal(t, test.status, code)
		assert.Equal(t, test.code, body["errcode"])
		assert.NotContains(t, body, "chunk")
	}
	code, _ = call(t, h, "/_matrix/client/v3/rooms/"+url.PathEscape("!"+room.String()+":evil.test")+"/messages")
	assert.Equal(t, http.StatusNotFound, code, "a foreign room is never resolved")
	sync.pageErr = fmt.Errorf("db down")
	code, _ = call(t, h, path)
	assert.Equal(t, http.StatusInternalServerError, code)
}

// /event and /context read only events the actor can currently read in that room, answer unreadable and
// absent distinctly for authenticated readers, and continue from the context page's edges.
func TestRoomEventAndContextRoutes(t *testing.T) {
	viewer, other, room, event, before, after := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	view := func(id uuid.UUID) app.MessageView {
		return app.MessageView{Original: app.MessageRecord{ID: id, Kind: "text", SenderID: &other, OriginServerTS: time.Now(),
			Payload: json.RawMessage(`{"body":"x"}`)}}
	}
	sync := &fakeClassic{context: app.RoomContextPage{Event: view(event), Before: []app.MessageView{view(before)},
		After: []app.MessageView{view(after)}, Start: "c-start", End: "c-end",
		Members: app.RoomMembership{RoomID: room, Members: []app.RoomMember{{ActorID: other, Membership: "join"}}}}}
	routes, h := syncServer(t, sync, Session{ActorID: viewer, DeviceID: "DEV", Authority: app.MessageAuthorityBearer})
	base := "/_matrix/client/v3/rooms/" + url.PathEscape(routes.IDs.Room(room))

	code, body := call(t, h, base+"/event/"+url.PathEscape(Event(event)))
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, Event(event), body["event_id"])
	assert.Equal(t, app.RoomContextRequest{Actor: viewer, Room: room, Event: event}, sync.gotContext)

	code, body = call(t, h, base+"/context/"+url.PathEscape(Event(event)))
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, defaultContextLimit, sync.gotContext.Limit)
	assert.Equal(t, Event(event), at(body, "event", "event_id"))
	assert.Equal(t, Event(before), at(body, "events_before", 0, "event_id"))
	assert.Equal(t, Event(after), at(body, "events_after", 0, "event_id"))
	assert.Equal(t, routes.IDs.User(other), at(body, "state", 0, "state_key"))
	for key, want := range map[string]string{"start": "c-start", "end": "c-end"} {
		got, err := routes.Tokens.OpenBackfill(viewer, room, body[key].(string))
		require.NoError(t, err)
		assert.Equal(t, want, got, key)
	}

	for _, bad := range []string{
		"/_matrix/client/v3/rooms/" + url.PathEscape("!"+room.String()+":evil.test") + "/event/" + url.PathEscape(Event(event)),
		base + "/event/" + url.PathEscape("$"+strings.ToUpper(event.String())),
	} {
		code, body := call(t, h, bad)
		assert.Equal(t, http.StatusNotFound, code, bad)
		assert.Equal(t, "M_NOT_FOUND", body["errcode"])
	}
	_, body = call(t, h, base+"/context/"+url.PathEscape(Event(event))+"?limit=-1")
	assert.Equal(t, "M_INVALID_PARAM", body["errcode"])
	for _, err := range []error{domain.ErrForbidden, domain.ErrNotFound} {
		sync.contextErr = fmt.Errorf("read: %w", err)
		for _, route := range []string{"/event/", "/context/"} {
			code, body := call(t, h, base+route+url.PathEscape(Event(event)))
			assert.Equal(t, http.StatusNotFound, code)
			assert.Equal(t, "M_NOT_FOUND", body["errcode"])
			assert.NotContains(t, body, "event")
		}
	}
	sync.contextErr = fmt.Errorf("db down")
	code, _ = call(t, h, base+"/context/"+url.PathEscape(Event(event)))
	assert.Equal(t, http.StatusInternalServerError, code)
}

// Fail closed: an event the adapter cannot render fails the whole response with an opaque 500; it is never
// dropped from a timeline that then looks complete.
func TestUnrenderableEventsFailTheResponse(t *testing.T) {
	viewer, room, sender := uuid.New(), uuid.New(), uuid.New()
	bad := app.MessageView{Original: app.MessageRecord{ID: uuid.New(), Kind: "undeclared", SenderID: &sender, Payload: json.RawMessage(`{}`)}}
	sync := &fakeClassic{
		page:    app.RoomMessagesPage{Events: []app.MessageView{bad}},
		context: app.RoomContextPage{Event: bad},
	}
	routes, h := syncServer(t, sync, Session{ActorID: viewer, DeviceID: "DEV", Authority: app.MessageAuthorityBearer})
	base := "/_matrix/client/v3/rooms/" + url.QueryEscape(routes.IDs.Room(room))
	for _, target := range []string{base + "/messages", base + "/context/" + url.QueryEscape(Event(uuid.New()))} {
		code, body := call(t, h, target)
		assert.Equal(t, http.StatusInternalServerError, code, target)
		assert.Equal(t, "internal error", body["error"], target)
	}
	sync.context = app.RoomContextPage{Event: app.MessageView{Original: app.MessageRecord{Kind: "text", SenderID: &sender, Payload: json.RawMessage(`{}`)}},
		Before: []app.MessageView{bad}}
	code, _ := call(t, h, base+"/context/"+url.QueryEscape(Event(uuid.New())))
	assert.Equal(t, http.StatusInternalServerError, code, "a neighbour that cannot render fails the context too")
	sync.context.Event.Original.SenderID = nil
	code, body := call(t, h, base+"/event/"+url.QueryEscape(Event(uuid.New())))
	assert.Equal(t, http.StatusInternalServerError, code, "an event without a sender refuses the request")
	assert.Equal(t, "M_UNKNOWN", body["errcode"])
	assert.NotContains(t, body, "event_id")
	_, err := SyncStates{Computed: failingComputed{}}.RoomStates(context.Background(), viewer, []uuid.UUID{room}, app.SyncRoomFacts{})
	assert.Error(t, err, "a computed-state failure is never an empty room")
	assert.Equal(t, "M_FORBIDDEN: no", Forbidden("no").Error())
}

type failingComputed struct{}

func (failingComputed) RoomStates(context.Context, uuid.UUID, []uuid.UUID) (map[uuid.UUID][]app.SyncStateEvent, error) {
	return nil, errors.New("m6 down")
}
func (failingComputed) Cleared(string) json.RawMessage { return nil }

// cs-subset-design §2 signed-out parity: a peek read with the anonymous session reaches the app as the canonical
// anonymous actor under the same verdicts, and it can never borrow another actor’s history cursor.
func TestPeekRoutesServeTheAnonymousActor(t *testing.T) {
	room, other := uuid.New(), uuid.New()
	sync := &fakeClassic{page: app.RoomMessagesPage{}, state: app.RoomStateView{}}
	anonymous := Session{ActorID: entity.AnonymousActorID}
	routes, h := syncServer(t, sync, anonymous)
	base := "/_matrix/client/v3/rooms/" + url.QueryEscape(routes.IDs.Room(room))

	code, _ := call(t, h, base+"/messages")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, entity.AnonymousActorID, sync.gotPage.Actor)
	require.Equal(t, http.StatusOK, callRaw(t, h, base+"/state").Code)
	assert.Equal(t, room, sync.gotRoom)

	pos, err := routes.Tokens.seal(tokenConversationSnapshot, app.ConversationSnapshot{Snapshot: "100:105:101"})

	require.NoError(t, err)
	_, body := call(t, h, base+"/messages?from="+url.QueryEscape(pos))
	assert.Equal(t, "M_INVALID_PARAM", body["errcode"], "a sync snapshot does not name a room boundary")
	foreign, err := routes.Tokens.SealBackfill(other, room, "c")
	require.NoError(t, err)
	_, body = call(t, h, base+"/messages?from="+url.QueryEscape(foreign))
	assert.Equal(t, "M_INVALID_PARAM", body["errcode"], "another actor's backfill is refused")

	// A refused anonymous peek is 404 M_NOT_FOUND on every peek route (an authenticated caller keeps 403).
	refused := fmt.Errorf("read: %w", domain.ErrForbidden)
	sync.pageErr, sync.stateErr, sync.contextErr = refused, refused, fmt.Errorf("read: %w", domain.ErrNotFound)
	evil := "/_matrix/client/v3/rooms/" + url.PathEscape("!"+room.String()+":evil.test")
	for _, path := range []string{base + "/messages", base + "/state", base + "/state/m.room.name", base + "/event/" + url.PathEscape(Event(room)),
		base + "/context/" + url.PathEscape(Event(room)), evil + "/messages", evil + "/state"} {
		code, body := call(t, h, path)
		assert.Equal(t, http.StatusNotFound, code, path)
		assert.Equal(t, "M_NOT_FOUND", body["errcode"], path)
	}
}
