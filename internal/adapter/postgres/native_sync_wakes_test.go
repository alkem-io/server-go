package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Committed hints reach only an indexed actor/room, with a broadcast on connect or empty payload.
func TestNativeStreamWakesRouteNotifications(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wakes := NewNativeStreamWakes(pgscope.New(pool), zap.NewNop())
	actorA, actorB := uuid.New(), uuid.New()
	roomA, roomB := uuid.New(), uuid.New()
	a, watchA, _, cancelA := wakes.SubscribeActor(actorA)
	defer cancelA()
	b, watchB, _, cancelB := wakes.SubscribeActor(actorB)
	defer cancelB()
	watchA([]app.ConversationSyncRoom{{ID: roomA}})
	watchB([]app.ConversationSyncRoom{{ID: roomB}})
	go wakes.Run(ctx)

	notify := func(payload string) {
		t.Helper()
		_, err := pool.Exec(ctx, "SELECT pg_notify('native_stream', $1)", payload)
		require.NoError(t, err)
	}
	// A broadcast holds the lock until every subscriber has its hint, so taking it after one wake means the others
	// have theirs or never will.
	delivered := func() {
		wakes.mu.Lock()
		defer wakes.mu.Unlock()
	}
	awaitWake(t, a, "connect broadcast")
	awaitWake(t, b, "connect broadcast")
	notify(roomA.String())
	awaitWake(t, a, "room A notification")
	delivered()
	require.Empty(t, b, "room B did not receive room A's hint")
	notify(actorB.String())
	awaitWake(t, b, "actor B notification")
	delivered()
	require.Empty(t, a, "actor A did not receive actor B's hint")
	watchB([]app.ConversationSyncRoom{{ID: roomA}})
	notify(roomA.String())
	awaitWake(t, a, "room A notification")
	awaitWake(t, b, "changed room subscription")
	notify("")
	awaitWake(t, a, "empty payload")
	awaitWake(t, b, "empty payload")
	cancelB()
	_, err := pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
 WHERE datname = current_database() AND query = 'LISTEN "native_stream"'`)
	require.NoError(t, err)
	awaitWake(t, a, "re-established after the listen connection dropped")
	delivered()
	require.Empty(t, b, "a cancelled waiter must not be woken")
}

// A waiter learns which keys its stream hints named, so a woken read can read only those rooms again. A hint before
// its first watch, an empty payload or a reconnect asks for a full read; typing records nothing; taking clears.
func TestNativeStreamWakesNameTheHintedRooms(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wakes := NewNativeStreamWakes(pgscope.New(pool), zap.NewNop())
	actor, roomA, roomB, early := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	wake, watch, hinted, stop := wakes.SubscribeActor(actor)
	defer stop()
	go wakes.Run(ctx)
	awaitWake(t, wake, "connect broadcast")
	notify := func(payload string) {
		t.Helper()
		_, err := pool.Exec(ctx, "SELECT pg_notify('native_stream', $1)", payload)
		require.NoError(t, err)
		awaitWake(t, wake, payload)
	}
	notify(early.String())
	_, all := hinted()
	require.True(t, all, "a hint before the first watch asks for a full read")
	watch([]app.ConversationSyncRoom{{ID: roomA}, {ID: roomB}})
	notify(roomA.String())
	notify(roomB.String())
	rooms, all := hinted()
	require.False(t, all)
	require.Equal(t, map[uuid.UUID]bool{roomA: true, roomB: true}, rooms, "the hints since the last take, coalesced")
	rooms, all = hinted()
	require.False(t, all)
	require.Empty(t, rooms, "taking clears")
	wakes.WakeTyping(roomA)
	require.False(t, <-wake, "typing asks for no snapshot read")
	rooms, _ = hinted()
	require.Empty(t, rooms, "typing reads no room again")
	notify(actor.String())
	rooms, _ = hinted()
	require.Equal(t, map[uuid.UUID]bool{actor: true}, rooms, "the actor's own key is no room of the read")
	notify("")
	_, all = hinted()
	require.True(t, all, "an empty payload asks for a full read")
}

// A message wakes every sync watching its room. A private read marker write (fully_read or a private receipt) wakes
// only its reader's syncs (S17); a public receipt wakes the room's.
func TestMessageAndReadMarkerWritesWakeTheirRoomOrTheirReader(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	owner, peer, _ := creationTestActors(t, pool)
	store := registeredStore(t, pgscope.New(pool))
	conversations := app.ConversationService{Rooms: store}
	room, err := conversations.CreateConversation(conversationCreateActor(ctx, peer), app.CreateConversationInput{Invitees: []uuid.UUID{owner}})
	require.NoError(t, err)
	wakes := NewNativeStreamWakes(pgscope.New(pool), zap.NewNop())
	own, watchOwn, _, cancelOwn := wakes.SubscribeActor(owner)
	defer cancelOwn()
	other, watchOther, _, cancelOther := wakes.SubscribeActor(peer)
	defer cancelOther()
	fence, watchFence, _, cancelFence := wakes.SubscribeActor(uuid.New())
	defer cancelFence()
	fenceRoom := uuid.New()
	watchOwn([]app.ConversationSyncRoom{{ID: room}})
	watchOther([]app.ConversationSyncRoom{{ID: room}})
	watchFence([]app.ConversationSyncRoom{{ID: fenceRoom}})
	go wakes.Run(ctx)
	for _, wake := range []<-chan bool{own, other, fence} {
		awaitWake(t, wake, "connect broadcast")
	}
	var anchor uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,payload)
 SELECT $1,1,id,$2,'{"body":"Message","refs":{"actors":[],"subjects":[]}}'
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text' RETURNING id`, room, peer).Scan(&anchor))
	awaitWake(t, own, "a message wakes its room")
	awaitWake(t, other, "a message wakes its room")
	reader := conversationCreateActor(ctx, owner)
	controls, kinds, err := store.MatrixReadMarks(reader)
	require.NoError(t, err)
	mark := func(wire, payload string) {
		t.Helper()
		_, err := (&app.NativeMessageService{Controls: controls}).QueueState(reader, []app.MessageWrite{{ScopeID: room,
			KindID: kinds[wire], RelationID: &anchor, Payload: json.RawMessage(payload)}})
		require.NoError(t, err)
	}
	for _, private := range []struct{ wire, payload string }{
		{"m.fully_read", `{"refs":{"actors":[],"subjects":[]}}`},
		{"m.read.private", `{"category":"unthreaded","refs":{"actors":[],"subjects":[]}}`},
	} {
		mark(private.wire, private.payload)
		_, err := pool.Exec(ctx, "SELECT pg_notify('native_stream',$1)", fenceRoom.String())
		require.NoError(t, err)
		awaitWake(t, fence, "hints arrive in commit order")
		awaitWake(t, own, private.wire+" wakes its reader")
		require.Empty(t, other, private.wire+" does not wake another member")
	}
	mark("m.read", `{"category":"unthreaded","refs":{"actors":[],"subjects":[]}}`)
	awaitWake(t, own, "a public receipt wakes its room")
	awaitWake(t, other, "a public receipt wakes its room")
}

// A conversation grant wakes the grantee's own syncs whatever its actor type, never every waiting sync: a conversation
// joins a sync only through its reader's own credential.
func TestConversationGrantWakesOnlyItsGrantee(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	user, peer, _ := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: registeredStore(t, pgscope.New(pool))}
	room, err := conversations.CreateConversation(conversationCreateActor(ctx, user), app.CreateConversationInput{Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)
	var organization uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `WITH e AS (SELECT create_entity_with_profile('organization',platform_id(),NULL,
 'Granted organization',p_created_by=>'00000000-0000-0000-0000-00000000000b') AS id)
 INSERT INTO organization(id) SELECT id FROM e RETURNING id`).Scan(&organization))
	wakes := NewNativeStreamWakes(pgscope.New(pool), zap.NewNop())
	grantee, watchGrantee, _, cancelGrantee := wakes.SubscribeActor(organization)
	defer cancelGrantee()
	bystander, watchBystander, _, cancelBystander := wakes.SubscribeActor(peer)
	defer cancelBystander()
	fence, watchFence, _, cancelFence := wakes.SubscribeActor(uuid.New())
	defer cancelFence()
	fenceRoom := uuid.New()
	watchGrantee(nil)
	watchBystander([]app.ConversationSyncRoom{{ID: uuid.New()}})
	watchFence([]app.ConversationSyncRoom{{ID: fenceRoom}})
	go wakes.Run(ctx)
	for _, wake := range []<-chan bool{grantee, bystander, fence} {
		awaitWake(t, wake, "connect broadcast")
	}
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, user.String()); err != nil {
			return err
		}
		return sqlc.New(tx).GrantConversationRole(ctx, sqlc.GrantConversationRoleParams{RoomID: room, Target: organization, Role: "member"})
	}))
	_, err = pool.Exec(ctx, "SELECT pg_notify('native_stream',$1)", fenceRoom.String())
	require.NoError(t, err)
	awaitWake(t, fence, "hints arrive in commit order")
	awaitWake(t, grantee, "the grant wakes its grantee")
	require.Empty(t, bystander, "an organization's grant wakes no other sync")
}

func awaitWake(t *testing.T, wake <-chan bool, what string) {
	t.Helper()
	select {
	case reread := <-wake:
		require.True(t, reread, "a stream hint asks for a snapshot read: %s", what)
	case <-time.After(5 * time.Second):
		t.Fatalf("no wake: %s", what)
	}
}

// A typing change wakes only the syncs watching its room and asks for no snapshot read; a stream hint arriving
// while that typing hint is pending still asks for one.
func TestNativeStreamWakesRouteTypingByRoom(t *testing.T) {
	wakes := NewNativeStreamWakes(nil, zap.NewNop())
	roomA, roomB := uuid.New(), uuid.New()
	a, watchA, _, cancelA := wakes.SubscribeActor(uuid.New())
	defer cancelA()
	b, watchB, _, cancelB := wakes.SubscribeActor(uuid.New())
	defer cancelB()
	watchA([]app.ConversationSyncRoom{{ID: roomA}})
	watchB([]app.ConversationSyncRoom{{ID: roomB}})
	wakes.WakeTyping(roomA)
	require.Len(t, a, 1)
	require.False(t, <-a, "typing alone leaves the snapshot current")
	require.Empty(t, b, "typing in room A does not wake a sync of room B")
	wakes.WakeTyping(roomA)
	wakes.broadcast(roomA.String())
	require.Len(t, a, 1)
	require.True(t, <-a, "a pending typing hint does not absorb a stream change")
}

// An unreachable database fails every sync read, and the LISTEN loop keeps retrying until shutdown instead
// of exiting or spinning.
func TestNativeSyncReadsAndWakesUnderDatabaseOutage(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	closed, err := pgxpool.New(context.Background(), pool.Config().ConnString())
	require.NoError(t, err)
	closed.Close()
	bound := uuid.New()
	ctx := app.WithActor(context.Background(), app.ActorContext{Requester: bound, Effective: bound})
	store := NewStore(pgscope.New(closed), deploymentconfig.DefaultCorePolicy())
	_, err = store.ReadConversationSync(ctx, app.ConversationSyncRead{Limit: 10, ConversationRooms: []uuid.UUID{}})
	assert.Error(t, err)
	assert.NotErrorIs(t, err, app.ErrActorUnbound, "the outage, not the actor binding, fails the read")

	unreachable, err := pgxpool.New(context.Background(), "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	require.NoError(t, err)
	t.Cleanup(unreachable.Close)
	runCtx, stop := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer stop()
	done := make(chan struct{})
	go func() { NewNativeStreamWakes(pgscope.New(unreachable), zap.NewNop()).Run(runCtx); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the listener stops at shutdown")
	}
	assert.ErrorIs(t, runCtx.Err(), context.DeadlineExceeded, "it retried until shutdown rather than exiting early")
}

// A presence or show-online change wakes no sync, neither the actor's own nor a peer's: it goes out with the next
// response something else brings, or at the long-poll timeout.
func TestPresenceChangesWakeNoSync(t *testing.T) {
	pool, _, _ := matrixDeliveryFixture(t, deploymentconfig.DefaultCorePolicy())
	store := registeredStore(t, pgscope.New(pool))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	actor, _ := modelUser(t, pool)
	peer, _ := modelUser(t, pool)
	shared := wakeConversationRoom(t, pool, actor, peer)
	probeRoom := uuid.New()

	wakes := NewNativeStreamWakes(pgscope.New(pool), zap.NewNop())
	own, watchOwn, _, cancelOwn := wakes.SubscribeActor(actor)
	defer cancelOwn()
	peers, watchPeer, _, cancelPeer := wakes.SubscribeActor(peer)
	defer cancelPeer()
	probe, watchProbe, _, cancelProbe := wakes.SubscribeActor(uuid.New())
	defer cancelProbe()
	watchOwn([]app.ConversationSyncRoom{{ID: shared}})
	watchPeer([]app.ConversationSyncRoom{{ID: shared}})
	watchProbe([]app.ConversationSyncRoom{{ID: probeRoom}})
	go wakes.Run(ctx)
	for _, wake := range []<-chan bool{own, peers, probe} {
		awaitWake(t, wake, "connect broadcast")
	}

	actorCtx := app.WithMessageIdentity(app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor}),
		app.MessageIdentity{DeviceID: "presence-device", Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession})
	require.NoError(t, store.SetMatrixPresence(actorCtx, "online", "In a workshop", time.Second))
	require.NoError(t, store.SetMatrixPreference(actorCtx, "chat_presence", []byte(`{"show_online":false}`)))
	// Notifications reach the listener in commit order, so once the probe's arrives, any hint of the writes has too.
	_, err := pool.Exec(ctx, `SELECT pg_notify('native_stream', $1::text)`, probeRoom.String())
	require.NoError(t, err)
	awaitWake(t, probe, "the probe hint committed after the presence writes")
	require.Empty(t, own, "a presence change wakes not even the actor's own sync")
	require.Empty(t, peers, "a presence change wakes no peer's sync")
}

func wakeConversationRoom(t *testing.T, pool *pgxpool.Pool, members ...uuid.UUID) uuid.UUID {
	t.Helper()
	var room uuid.UUID
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if err := tx.QueryRow(t.Context(), `INSERT INTO entity(entity_type,parent_id,created_by)
 SELECT 'room', id, $1 FROM entity WHERE entity_type='messaging' AND parent_id=platform_id() RETURNING id`, members[0]).Scan(&room); err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `INSERT INTO room(id,kind) VALUES($1,'group')`, room); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
 SELECT actor,$2,'member','user','room' FROM unnest($1::uuid[]) actor`, members, room)
		return err
	}))
	return room
}
