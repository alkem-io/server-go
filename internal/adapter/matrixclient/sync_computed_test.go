package matrixclient

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

type fakeSource map[uuid.UUID]app.RoomComputedState

func (f fakeSource) RoomComputedState(_ context.Context, _ uuid.UUID, rooms []uuid.UUID) (map[uuid.UUID]app.RoomComputedState, error) {
	out := map[uuid.UUID]app.RoomComputedState{}
	for _, id := range rooms {
		if st, ok := f[id]; ok {
			out[id] = st
		}
	}
	return out, nil
}

// Computed state serializes to Matrix state with both edge endpoints and the room context
// as local room addresses; a room without computed state has none, and clears are explicit. The room avatar is
// its owner actor's avatar locator through the one media codec; without a locator there is no m.room.avatar.
func TestComputedStateEventsSerializeTheCollapsedGraph(t *testing.T) {
	parent, space, child, owner, locator := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	ids := MatrixIDs{Server: "test"}
	source := fakeSource{space: {IsSpace: true, Name: "S", Topic: "t", ParentID: &parent,
		Children: []uuid.UUID{child}, OwningSpaceID: &owner, AvatarLocatorID: &locator}}
	c := ComputedStateEvents{IDs: ids, Source: source}

	out, err := c.RoomStates(context.Background(), uuid.New(), []uuid.UUID{space, uuid.New()})
	require.NoError(t, err)
	require.Len(t, out, 1, "a room without computed state has none")
	got := map[string]app.SyncStateEvent{}
	for _, ev := range out[space] {
		got[ev.Type+"|"+ev.StateKey] = ev
	}
	assert.JSONEq(t, `{"room_version":"11","m.federate":false,"type":"m.space"}`, string(got["m.room.create|"].Content))
	assert.JSONEq(t, `{"name":"S"}`, string(got["m.room.name|"].Content))
	assert.JSONEq(t, `{"topic":"t"}`, string(got["m.room.topic|"].Content))
	assert.JSONEq(t, `{"url":"`+ids.Media(locator)+`"}`, string(got["m.room.avatar|"].Content))
	var avatar struct {
		URL string `json:"url"`
	}
	require.NoError(t, json.Unmarshal(got["m.room.avatar|"].Content, &avatar))
	decoded, err := ids.ParseMedia(avatar.URL)
	require.NoError(t, err)
	assert.Equal(t, locator, decoded, "the room avatar URL decodes to its locator through the one codec")
	assert.JSONEq(t, `{"owning_space_id":"`+ids.Room(owner)+`"}`, string(got["io.alkemio.room_context|"].Content))
	up := got["m.space.parent|"+ids.Room(parent)]
	assert.JSONEq(t, `{"via":["test"],"canonical":true}`, string(up.Content))
	assert.Equal(t, parent, up.Ref)
	down := got["m.space.child|"+ids.Room(child)]
	assert.JSONEq(t, `{"via":["test"]}`, string(down.Content))
	assert.Equal(t, child, down.Ref)

	bare := source[space]
	bare.AvatarLocatorID = nil
	source[space] = bare
	out, err = c.RoomStates(context.Background(), uuid.New(), []uuid.UUID{space})
	require.NoError(t, err)
	for _, ev := range out[space] {
		assert.NotEqual(t, "m.room.avatar", ev.Type, "a room whose owner has no visible avatar locator has no m.room.avatar")
	}
	assert.JSONEq(t, `{"name":""}`, string(c.Cleared("m.room.name")))
	assert.JSONEq(t, `{"topic":""}`, string(c.Cleared("m.room.topic")))
	assert.JSONEq(t, `{}`, string(c.Cleared("m.space.child")))
}
