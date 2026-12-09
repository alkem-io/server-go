package matrixclient

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestClassicDeliveryOmitsUnchangedRoomsAndSendsZeroUnread(t *testing.T) {
	actor, roomID := uuid.New(), uuid.New()
	routes := &conversationRoutes{SyncRoutes: &SyncRoutes{Envelopes: Envelopes{IDs: MatrixIDs{Server: "matrix.test"}}}}
	room := app.ConversationSyncRoom{
		ID: roomID, State: app.RoomComputedState{Name: "Test room"},
		Unread: &app.ConversationUnread{Notifications: 3, Highlights: 1},
	}
	initial := &syncDelivery{}
	emptyTimeline := map[string]any{"events": []any{}, "limited": false}
	body, err := routes.joinedRoom(actor, room, emptyTimeline, nil, initial, true, nil)
	require.NoError(t, err)
	require.NotNil(t, body)
	require.Equal(t, room.Unread, body["unread_notifications"])
	encoded, err := json.Marshal(body)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), classicRoomMetadataKey)
	require.Len(t, initial.next.Rooms, 1)

	next := &syncDelivery{old: map[uuid.UUID][]deliveredKey{roomID: initial.next.Rooms[0].Keys}}
	body, err = routes.joinedRoom(actor, room, emptyTimeline, nil, next, false, nil)
	require.NoError(t, err)
	require.Nil(t, body)
	require.Len(t, next.next.Rooms, 1)
	require.Empty(t, next.lostRooms(), "omitting the response room does not revoke delivery")
	changed, err := routes.hasClassicChanges(actor, app.ConversationSyncPage{Rooms: []app.ConversationSyncRoom{room}}, next)
	require.NoError(t, err)
	require.False(t, changed)

	room.Unread = &app.ConversationUnread{}
	changed, err = routes.hasClassicChanges(actor, app.ConversationSyncPage{Rooms: []app.ConversationSyncRoom{room}}, next)
	require.NoError(t, err)
	require.True(t, changed)
	body, err = routes.joinedRoom(actor, room, emptyTimeline, nil, next, false, nil)
	require.NoError(t, err)
	require.NotNil(t, body)
	require.Equal(t, &app.ConversationUnread{}, body["unread_notifications"])
	require.Empty(t, body["state"].(map[string]any)["events"])
}

func TestSlidingDeliveryKeepsAnEmptyAcknowledgedRoomSet(t *testing.T) {
	ctx := t.Context()
	tokens, err := NewSyncTokens([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	store := slidingDeliveryFixture{rows: make(map[uuid.UUID][]byte)}
	save := func(pos conversationCursor, room uuid.UUID) conversationCursor {
		t.Helper()
		d, err := startSyncDelivery(ctx, store, pos, "device", slidingPosition, "room-list")
		require.NoError(t, err)
		if room != uuid.Nil {
			d.next.Rooms = append(d.next.Rooms, deliveredRoom{ID: room, Keys: []deliveredKey{}})
		}
		token, err := d.seal(ctx, tokens, slidingPosition, conversationCursor{})
		require.NoError(t, err)
		require.NoError(t, d.save(ctx))
		var next conversationCursor
		require.NoError(t, tokens.open(token, slidingPosition, &next))
		return next
	}
	empty := save(conversationCursor{}, uuid.Nil)
	room := uuid.New()
	latest := save(empty, room)
	require.Equal(t, empty.Delivery, latest.Delivery)
	require.NotEqual(t, empty.DeliveryHash, latest.DeliveryHash)
	require.Len(t, store.rows, 1)
	restarted, err := startSyncDelivery(ctx, store, empty, "device", slidingPosition, "room-list")
	require.NoError(t, err)
	require.Equal(t, empty.Delivery, restarted.id)
	require.Empty(t, restarted.old)
	other, err := startSyncDelivery(ctx, store, empty, "other-device", slidingPosition, "room-list")
	require.NoError(t, err)
	require.Nil(t, other.previous)
}
