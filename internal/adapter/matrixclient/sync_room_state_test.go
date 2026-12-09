package matrixclient

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// The state and member routes serve the room's current state and roster through the sync renderer,
// accept client-escaped IDs, and answer a room the actor does not read like an unknown one.
func TestRoomStateRoutesServeCurrentState(t *testing.T) {
	viewer, other, gone, room := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	locator := uuid.New()
	sync := &fakeClassic{}
	routes, h := syncServer(t, sync, Session{ActorID: viewer, DeviceID: "DEV", Authority: app.MessageAuthorityBearer})
	ids := routes.IDs
	member := func(id uuid.UUID, m string) app.SyncStateEvent {
		return app.SyncStateEvent{Type: "m.room.member", StateKey: ids.User(id), Ref: id, Content: json.RawMessage(`{"membership":"` + m + `"}`)}
	}
	sync.state = app.RoomStateView{
		Events: []app.SyncStateEvent{{Type: "m.room.name", Content: json.RawMessage(`{"name":"S › r"}`)},
			member(viewer, "join"), member(other, "join"), member(gone, "leave")},
		Members: app.RoomMembership{RoomID: room, Members: []app.RoomMember{{ActorID: viewer, Membership: "join"},
			{ActorID: other, Membership: "join"}, {ActorID: gone, Membership: "leave"}}},
		Profiles: map[uuid.UUID]app.SyncProfile{viewer: {}, other: {DisplayName: "O", AvatarLocatorID: &locator}},
	}
	// matrix-js escapes every path segment with encodeURIComponent.
	base := "/_matrix/client/v3/rooms/" + url.QueryEscape(ids.Room(room))

	rec := callRaw(t, h, base+"/state")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var all []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &all))
	require.Len(t, all, 4)
	assert.Equal(t, room, sync.gotRoom)
	assert.Equal(t, "@"+systemActor.String()+":test", all[0]["sender"])

	code, body := call(t, h, base+"/state/m.room.name")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "S › r", body["name"])
	code, body = call(t, h, base+"/state/m.room.member/"+url.QueryEscape(ids.User(other)))
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "join", body["membership"])
	code, body = call(t, h, base+"/state/m.room.topic")
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "M_NOT_FOUND", body["errcode"])

	_, body = call(t, h, base+"/members")
	assert.Len(t, body["chunk"], 3)
	_, body = call(t, h, base+"/members?membership=join")
	assert.Len(t, body["chunk"], 2)
	_, body = call(t, h, base+"/members?not_membership=join")
	assert.Equal(t, ids.User(gone), at(body, "chunk", 0, "state_key"))
	atToken, err := routes.Tokens.seal(tokenConversationSnapshot, app.ConversationSnapshot{Snapshot: "100:105:101"})
	require.NoError(t, err)
	code, _ = call(t, h, base+"/members?at="+url.QueryEscape(atToken))
	assert.Equal(t, http.StatusOK, code, "a signed snapshot token selects the current roster")
	wrongKind, err := routes.Tokens.SealBackfill(viewer, room, "1720000000042")
	require.NoError(t, err)
	_, body = call(t, h, base+"/members?at="+url.QueryEscape(wrongKind))
	assert.Equal(t, "M_INVALID_PARAM", body["errcode"])

	rec = callRaw(t, h, base+"/joined_members")
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, map[string]any{ids.User(viewer): map[string]any{},
		ids.User(other): map[string]any{"display_name": "O", "avatar_url": ids.Media(locator)}},
		body["joined"], "joined members only, with the faces the viewer may see; a face without a locator has no avatar_url")

	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrForbidden, http.StatusForbidden, "M_FORBIDDEN"},
		{domain.ErrNotFound, http.StatusNotFound, "M_NOT_FOUND"},
	} {
		sync.stateErr = fmt.Errorf("read: %w", test.err)
		for _, route := range []string{"/state", "/state/m.room.name", "/members", "/joined_members"} {
			code, body := call(t, h, base+route)
			assert.Equal(t, test.status, code)
			assert.Equal(t, test.code, body["errcode"])
			assert.NotContains(t, body, "chunk")
		}
	}
	code, _ = call(t, h, "/_matrix/client/v3/rooms/"+url.QueryEscape("!"+room.String()+":evil.test")+"/state")
	assert.Equal(t, http.StatusNotFound, code)
	sync.stateErr = fmt.Errorf("db down")
	code, _ = call(t, h, base+"/members")
	assert.Equal(t, http.StatusInternalServerError, code)
}
