package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

// m.marked_unread is the reader's own flag for a room: it takes the spec's {"unread": bool}, needs READ on the room,
// wakes the reader's own syncs, and rides with the room's tags in both sync reads.
func TestMatrixMarkedUnreadIsTheReadersRoomAccountData(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := registeredStore(t, pgscope.New(pool))
	viewer, peer, _ := creationTestActors(t, pool)
	viewerCtx := conversationCreateActor(ctx, viewer)
	room, err := (&app.ConversationService{Rooms: store}).CreateConversation(viewerCtx, app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)
	wakes := NewNativeStreamWakes(pgscope.New(pool), zap.NewNop())
	woken, _, _, stop := wakes.SubscribeActor(viewer)
	defer stop()
	go wakes.Run(ctx)
	awaitWake(t, woken, "connect broadcast")

	value, err := store.ReadMatrixMarkedUnread(viewerCtx, room)
	require.NoError(t, err)
	require.Nil(t, value, "a flag never set is absent")
	for _, invalid := range []string{`{}`, `{"unread":"yes"}`, `[]`} {
		require.ErrorIs(t, store.SetMatrixMarkedUnread(viewerCtx, room, json.RawMessage(invalid)), domain.ErrInvalid, invalid)
	}
	require.NoError(t, store.SetMatrixMarkedUnread(viewerCtx, room, json.RawMessage(`{"unread":true}`)))
	awaitWake(t, woken, "a marked-unread change wakes the reader's own syncs")
	value, err = store.ReadMatrixMarkedUnread(viewerCtx, room)
	require.NoError(t, err)
	require.JSONEq(t, `{"unread":true}`, string(value))
	value, err = store.ReadMatrixMarkedUnread(conversationCreateActor(ctx, peer), room)
	require.NoError(t, err)
	require.Nil(t, value, "the flag is the reader's own")

	// A classic or sliding sync names its rooms; one that also reads preferences takes all the reader's room data.
	for _, read := range []app.ConversationSyncRead{{Room: &room, RoomTags: true}, {Room: &room, RoomTags: true, Preferences: true}} {
		page, err := store.ReadConversationSync(viewerCtx, read)
		require.NoError(t, err)
		require.Len(t, page.Rooms, 1)
		require.JSONEq(t, `{"unread":true}`, string(page.Rooms[0].MarkedUnread), "the sync read carries the flag")
	}

	_, err = pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, viewer, room)
	require.NoError(t, err)
	require.ErrorIs(t, store.SetMatrixMarkedUnread(viewerCtx, room, json.RawMessage(`{"unread":false}`)), domain.ErrForbidden)
	_, err = store.ReadMatrixMarkedUnread(viewerCtx, room)
	require.ErrorIs(t, err, domain.ErrForbidden, "a room the reader can no longer read is refused")
}
