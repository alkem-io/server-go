package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNativeSlidingSnapshotUsesSelectedTimelineAndActualActivity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	author, viewer, unseen := creationTestActors(t, pool)
	authorCtx := conversationCreateActor(ctx, author)
	conversations := app.ConversationService{Rooms: store}
	create := func(direct bool, peer uuid.UUID) uuid.UUID {
		t.Helper()
		room, err := conversations.CreateConversation(authorCtx, app.CreateConversationInput{Direct: direct, Invitees: []uuid.UUID{peer}})
		require.NoError(t, err)
		return room
	}
	one, two, three, hidden := create(true, viewer), create(false, viewer), create(false, viewer), create(true, unseen)
	write := func(room, sender uuid.UUID, at int64, mentions bool) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,$2,id,$3,CASE WHEN $4::boolean THEN jsonb_build_object('body','Mention','mentions',jsonb_build_object('actors',ARRAY[$5::uuid]))
 ELSE '{"body":"Message"}'::jsonb END || '{"refs":{"actors":[],"subjects":[]}}'
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`,
			room, at, sender, mentions, viewer).Scan(&id))
		return id
	}
	old := write(one, author, 1, true)
	write(one, viewer, 2, false)
	write(two, author, 3, false)
	oldThird := write(three, author, 4, false)
	write(hidden, author, 700, false)
	for room, event := range map[uuid.UUID]uuid.UUID{one: old, three: oldThird} {
		_, err := pool.Exec(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,owner_actor_id,state_key,relation_id,relation_kind,payload)
 SELECT $1,7,id,$2,$2,'m.fully_read',$3,'fully_read','{"refs":{"actors":[],"subjects":[]}}'
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='fully_read'`, room, viewer, event)
		require.NoError(t, err)
	}
	viewerCtx := conversationCreateActor(ctx, viewer)
	before, err := store.ReadConversationSync(viewerCtx, app.ConversationSyncRead{})
	require.NoError(t, err)
	live := write(one, author, 5, false)
	write(three, author, 8, false)
	latestThird := write(three, author, 9, false)

	trace := &profileTrace{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	read := registeredStore(t, pgscope.New(traced)).WithNativeRoster(ReadNativeRosterHolders)
	trace.names = nil
	selected := []uuid.UUID{}
	page, err := read.ReadConversationSync(viewerCtx, app.ConversationSyncRead{Since: &before.Next, Markers: true,
		SelectRooms: func(rooms []app.ConversationSyncRoom) map[uuid.UUID]app.ConversationSyncWindow {
			for _, room := range rooms {
				if room.IsConversation {
					selected = append(selected, room.ID)
				}
				if room.ID == one {
					require.Equal(t, int64(5), room.Activity, "the viewer's own marker does not bump the room")
				}
			}
			return map[uuid.UUID]app.ConversationSyncWindow{
				one: {Limit: 3, Fresh: true, FullRoster: true}, two: {Limit: 0, Fresh: true},
				three: {Limit: 1}, hidden: {Limit: 1, Fresh: true},
			}
		}})
	require.NoError(t, err)
	require.ElementsMatch(t, []uuid.UUID{one, two, three}, selected)
	require.Len(t, page.Rooms, 3)
	for _, name := range []string{"NativeSyncConversationTimeline", "ReadMatrixRoomMarkers", "NativeRosterRooms", "NativeRosterCandidates", "ReadNativeRosterHolders"} {
		require.Equal(t, 1, countReadQuery(trace.names, name), name)
	}
	require.Zero(t, countReadQuery(trace.names, "GetNativeWorldReadable"))
	for _, room := range page.Rooms {
		switch room.ID {
		case one:
			require.Len(t, room.Timeline, 3)
			require.Equal(t, live, room.Timeline[0].ID)
			require.Equal(t, old, room.Timeline[2].ID, "an expanded window includes older rows")
			require.Equal(t, 1, room.NumLive)
			require.Len(t, room.Markers, 1, "an expanded window includes its current marker")
			require.Equal(t, &app.ConversationUnread{Notifications: 2, Highlights: 1}, room.Unread,
				"unread excludes the viewer's message and is independent of fully_read")
		case two:
			require.Empty(t, room.Timeline)
			require.Equal(t, &app.ConversationUnread{Notifications: 1}, room.Unread, "the window does not cap unread")
		case three:
			require.Len(t, room.Timeline, 1)
			require.Equal(t, latestThird, room.Timeline[0].ID)
			require.True(t, room.Limited)
			require.Equal(t, 1, room.NumLive)
			require.Empty(t, room.Markers, "a continued window skips the marker already in its snapshot")
		}
	}
}
