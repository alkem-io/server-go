package postgres

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// A room wake reads, in its own snapshot, only the rooms of the last page with rows that page did not show. Another
// member's private marker is no change: the check and the peers' presence are all it reads. Rows in two rooms, the
// second committed after the first, re-read both through one projection and keep the third room as it was. A
// membership row reads everything again.
func TestConversationSyncRoomWakeReadsOnlyChangedRooms(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	author, viewer, outsider := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	var rooms [3]uuid.UUID
	for i := range rooms {
		room, err := conversations.CreateConversation(conversationCreateActor(ctx, author), app.CreateConversationInput{Invitees: []uuid.UUID{viewer}})
		require.NoError(t, err)
		rooms[i] = room
	}
	at := int64(0)
	write := func(room uuid.UUID, kind string, owner *uuid.UUID, stateKey *string, relation *uuid.UUID, payload string) uuid.UUID {
		t.Helper()
		at++
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,owner_actor_id,
 state_key,relation_id,relation_kind,payload)
 SELECT $1,$2,id,$3,$4,$5,$6,CASE WHEN $6::uuid IS NULL THEN NULL ELSE $7 END,$8::jsonb || '{"refs":{"actors":[],"subjects":[]}}'
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name=$7 RETURNING id`,
			room, at, author, owner, stateKey, relation, kind, payload).Scan(&id))
		return id
	}
	text := func(room uuid.UUID) uuid.UUID { return write(room, "text", nil, nil, nil, `{"body":"Message"}`) }
	first := text(rooms[0])
	text(rooms[1])
	text(rooms[2])

	viewerCtx := conversationCreateActor(ctx, viewer)
	req := app.ConversationSyncRead{Limit: 10, Markers: true, Roster: true, Lazy: true, Unread: true,
		PresenceWait: 30 * time.Second, ConversationRooms: []uuid.UUID{}}
	initial, err := store.ReadConversationSync(viewerCtx, req)
	require.NoError(t, err)
	req.Since = &initial.Next
	prior, err := store.ReadConversationSync(viewerCtx, req)
	require.NoError(t, err)
	require.ElementsMatch(t, rooms[:], prior.Watched)

	trace := &profileTrace{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	read := registeredStore(t, pgscope.New(traced)).WithNativeRoster(ReadNativeRosterHolders)
	wake := func(last app.ConversationSyncPage) (app.ConversationSyncPage, []string) {
		t.Helper()
		trace.mu.Lock()
		trace.names = nil
		trace.mu.Unlock()
		woken := req
		woken.Prior = &last
		page, err := read.ReadConversationSync(viewerCtx, woken)
		require.NoError(t, err)
		trace.mu.Lock()
		defer trace.mu.Unlock()
		return page, slices.DeleteFunc(slices.Clone(trace.names), func(name string) bool { return name == "raw SQL" })
	}
	timeline := func(page app.ConversationSyncPage, room uuid.UUID) []uuid.UUID {
		t.Helper()
		var ids []uuid.UUID
		for _, r := range page.Rooms {
			if r.ID == room {
				for _, event := range r.Timeline {
					ids = append(ids, event.ID)
				}
				return ids
			}
		}
		t.Fatalf("room %s is missing from the page", room)
		return nil
	}

	key := "m.fully_read"
	write(rooms[0], "fully_read", &author, &key, &first, `{}`)
	quiet, names := wake(prior)
	require.Equal(t, []string{"NativeSyncConversationSnapshot", "NativeSyncChangedRooms", "NativeMatrixPeerPresence"}, names,
		"another member's private marker reads no room")
	require.NotEqual(t, prior.Next, quiet.Next, "the position moves on")
	require.Len(t, quiet.Rooms, 3)
	for _, room := range rooms {
		require.Empty(t, timeline(quiet, room))
	}

	second, third := text(rooms[1]), text(rooms[2])
	merged, names := wake(quiet)
	require.Equal(t, 1, countName(names, "NativeProjectedNodes"), "one projection of the changed rooms")
	require.NotContains(t, names, "NativeSyncConversationLeaves", "the full read is not run")
	require.Len(t, merged.Rooms, 3)
	require.Empty(t, timeline(merged, rooms[0]))
	require.Equal(t, []uuid.UUID{second}, timeline(merged, rooms[1]))
	require.Equal(t, []uuid.UUID{third}, timeline(merged, rooms[2]))

	member := outsider.String()
	write(rooms[0], "member", nil, &member, nil, `{"membership":"join"}`)
	_, names = wake(merged)
	require.Contains(t, names, "NativeSyncConversationLeaves", "a membership row reads everything again")
}

func countName(names []string, name string) int {
	n := 0
	for _, each := range names {
		if each == name {
			n++
		}
	}
	return n
}

// A conversation joins a sync only through the reader's own credential, so granting a participant that is not a
// user wakes that participant's own syncs to read everything, never every waiting sync.
func TestConversationGrantWakesTheParticipantKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	author, _, _ := creationTestActors(t, pool)
	room := wakeConversationRoom(t, pool, author)
	var guest uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_guest_graph('Guest',$1,now()+interval '1 hour')`, uuid.NewString()).Scan(&guest))
	listener, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer listener.Release()
	_, err = listener.Exec(ctx, `LISTEN native_stream`)
	require.NoError(t, err)
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, author.String()); err != nil {
			return err
		}
		return sqlc.New(tx).GrantConversationRole(ctx, sqlc.GrantConversationRoleParams{Target: guest, RoomID: room, Role: "member"})
	}))
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	notification, err := listener.Conn().WaitForNotification(wait)
	require.NoError(t, err)
	require.Equal(t, pgscope.NativeAccessHint+guest.String(), notification.Payload)
}
