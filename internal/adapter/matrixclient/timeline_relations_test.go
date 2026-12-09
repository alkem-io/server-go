package matrixclient

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// /relations maps its filters onto the relation kinds this wire carries, pages with backfill tokens of this
// actor and room, reports its recursion depth only when asked to recurse, and refuses what it cannot honour.
func TestRoomRelationsMapsTheRouteOntoTheRelationsRead(t *testing.T) {
	viewer, other, room, target, reaction := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	sync := &fakeClassic{relations: app.ConversationEventPage{Next: 31, Events: []app.MessageRecord{{
		ID: reaction, Kind: "reaction", SenderID: &other, RelationID: &target, RelationKind: "reaction",
		OriginServerTS: time.Now(), Payload: json.RawMessage(`{"key":"+1"}`)}}}}
	sess := Session{ActorID: viewer, DeviceID: "DEV", Authority: app.MessageAuthorityBearer}
	routes, h := syncServer(t, sync, sess)
	base := "/_matrix/client/v1/rooms/" + url.PathEscape(routes.IDs.Room(room)) + "/relations/" + url.PathEscape(Event(target))
	scope := relatedScope{Actor: viewer, Room: room, Event: target, Selection: "false/3/reaction,replace,thread"}
	position := int64(72)
	from, err := routes.Tokens.seal(relatedToken, relatedCursor{Scope: scope, Position: position})
	require.NoError(t, err)

	code, body := call(t, h, base+"?dir=b&limit=5&recurse=true&from="+url.QueryEscape(from))
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, app.ConversationRelationRead{Room: room, Event: target, Kinds: []string{"reaction", "replace", "thread"},
		Depth: app.MaxRelationDepth, From: &position, Limit: 5}, sync.gotRel)
	assert.Equal(t, Event(reaction), at(body, "chunk", 0, "event_id"))
	assert.Equal(t, "m.annotation", at(body, "chunk", 0, "content", "m.relates_to", "rel_type"))
	assert.Equal(t, float64(app.MaxRelationDepth), body["recursion_depth"])
	assert.Equal(t, from, body["prev_batch"])
	next, err := routes.relatedPosition(body["next_batch"].(string), scope)
	require.NoError(t, err)
	require.NotNil(t, next)
	assert.Equal(t, int64(31), *next)
	code, body = call(t, h, base+"/m.annotation?dir=b&recurse=true&from="+url.QueryEscape(from))
	assert.Equal(t, http.StatusBadRequest, code, body)
	contextToken, err := routes.Tokens.SealBackfill(viewer, room, "72")
	require.NoError(t, err)
	code, body = call(t, h, base+"?dir=f&recurse=true&from="+url.QueryEscape(contextToken))
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, &position, sync.gotRel.From)
	assert.True(t, sync.gotRel.Forward)
	assert.Equal(t, contextToken, body["prev_batch"])

	sync.relations = app.ConversationEventPage{}
	for path, kinds := range map[string][]string{
		"/m.annotation":                {"reaction"},
		"/m.replace":                   {"replace"},
		"/m.annotation/m.reaction":     {"reaction"},
		"/m.replace/m.room.message":    {"replace"},
		"/m.annotation/m.room.message": nil,
		"/m.thread":                    {"thread"},
		"/m.reference":                 nil,
	} {
		code, body := call(t, h, base+path+"?dir=f&recurse=false")
		require.Equal(t, http.StatusOK, code, path)
		assert.Equal(t, kinds, sync.gotRel.Kinds, path)
		assert.Equal(t, int32(1), sync.gotRel.Depth, path)
		assert.True(t, sync.gotRel.Forward, path)
		assert.Equal(t, map[string]any{"chunk": []any{}}, body, "%s: no next_batch at the end and no recursion_depth unless recursing", path)
	}

	elsewhere, err := routes.Tokens.SealBackfill(viewer, uuid.New(), "c")
	require.NoError(t, err)
	for _, bad := range []string{"?dir=up", "?recurse=yes", "?limit=-1", "?to=t", "?from=" + url.QueryEscape(elsewhere)} {
		_, body := call(t, h, base+bad)
		assert.Equal(t, "M_INVALID_PARAM", body["errcode"], bad)
	}
	for _, path := range []string{
		"/_matrix/client/v1/rooms/" + url.PathEscape("!"+room.String()+":evil.test") + "/relations/" + url.PathEscape(Event(target)),
		"/_matrix/client/v1/rooms/" + url.PathEscape(routes.IDs.Room(room)) + "/relations/not-an-event",
	} {
		code, body := call(t, h, path)
		assert.Equal(t, http.StatusNotFound, code, path)
		assert.Equal(t, "M_NOT_FOUND", body["errcode"], path)
	}
	sync.relErr = domain.ErrForbidden
	code, body = call(t, h, base)
	assert.Equal(t, http.StatusForbidden, code, "an unreadable room is refused")
	assert.Equal(t, "M_FORBIDDEN", body["errcode"])
	_, anonymous := syncServer(t, &fakeClassic{relErr: domain.ErrForbidden}, Session{ActorID: entity.AnonymousActorID})
	code, body = call(t, anonymous, base)
	assert.Equal(t, http.StatusNotFound, code, "a signed-out peek cannot tell an unreadable room from an absent one")
	assert.Equal(t, "M_NOT_FOUND", body["errcode"])
	sync.relErr = domain.ErrNotFound
	code, body = call(t, h, base)
	assert.Equal(t, http.StatusNotFound, code, "an absent room or target is not found")
	assert.Equal(t, "room or event not found", body["error"])
	sync.relErr = errors.New("db down")
	code, _ = call(t, h, base)
	assert.Equal(t, http.StatusInternalServerError, code)
	sync.relErr, sync.relations = nil, app.ConversationEventPage{Events: []app.MessageRecord{{ID: reaction, Kind: "undeclared"}}}
	code, _ = call(t, h, base)
	assert.Equal(t, http.StatusInternalServerError, code, "an unrenderable relation fails the page, never drops silently")
}
