package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Committed hints reach only an indexed actor/room, with a broadcast on connect or empty payload. A room key asks
// for the rooms with new rows; the actor's own key and an unkeyed hint ask for everything, and absorb a pending room wake.
func TestNativeStreamWakesRouteNotifications(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wakes := NewNativeStreamWakes(pgscope.New(pool), zap.NewNop())
	actorA, actorB := uuid.New(), uuid.New()
	roomA, roomB := uuid.New(), uuid.New()
	a, watchA, cancelA := wakes.SubscribeActor(actorA)
	defer cancelA()
	b, watchB, cancelB := wakes.SubscribeActor(actorB)
	defer cancelB()
	watchA([]app.ConversationSyncRoom{{ID: roomA}})
	watchB([]app.ConversationSyncRoom{{ID: roomB}})
	go wakes.Run(ctx)

	notify := func(payload string) {
		t.Helper()
		_, err := pool.Exec(ctx, "SELECT pg_notify('native_stream', $1)", payload)
		require.NoError(t, err)
	}
	awaitWake(t, a, app.WakeAccess, "connect broadcast")
	awaitWake(t, b, app.WakeAccess, "connect broadcast")
	notify(roomA.String())
	awaitWake(t, a, app.WakeRooms, "room A notification")
	require.Empty(t, b, "room B did not receive room A's hint")
	notify(actorB.String())
	awaitWake(t, b, app.WakeAccess, "actor B notification")
	require.Empty(t, a, "actor A did not receive actor B's hint")
	watchB([]app.ConversationSyncRoom{{ID: roomA}})
	notify(roomA.String())
	awaitWake(t, a, app.WakeRooms, "room A notification")
	awaitWake(t, b, app.WakeRooms, "changed room subscription")
	wakes.wake(roomA.String(), app.WakeRooms)
	wakes.wake(actorA.String(), app.WakeRooms)
	awaitWake(t, a, app.WakeAccess, "the actor's own key absorbs a pending room wake")
	awaitWake(t, b, app.WakeRooms, "room A notification")
	notify("")
	awaitWake(t, a, app.WakeAccess, "empty payload")
	awaitWake(t, b, app.WakeAccess, "empty payload")
	cancelB()
	_, err := pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
 WHERE datname = current_database() AND query = 'LISTEN "native_stream"'`)
	require.NoError(t, err)
	awaitWake(t, a, app.WakeAccess, "re-established after the listen connection dropped")
	require.Empty(t, b, "a cancelled waiter must not be woken")
}

func awaitWake(t *testing.T, wake <-chan app.SyncWake, want app.SyncWake, what string) {
	t.Helper()
	select {
	case kind := <-wake:
		require.Equal(t, want, kind, what)
	case <-time.After(5 * time.Second):
		t.Fatalf("no wake: %s", what)
	}
}

// A typing change wakes only the syncs watching its room and asks for no snapshot read; a room hint arriving
// while that typing hint is pending still asks for its rooms.
func TestNativeStreamWakesRouteTypingByRoom(t *testing.T) {
	wakes := NewNativeStreamWakes(nil, zap.NewNop())
	roomA, roomB := uuid.New(), uuid.New()
	a, watchA, cancelA := wakes.SubscribeActor(uuid.New())
	defer cancelA()
	b, watchB, cancelB := wakes.SubscribeActor(uuid.New())
	defer cancelB()
	watchA([]app.ConversationSyncRoom{{ID: roomA}})
	watchB([]app.ConversationSyncRoom{{ID: roomB}})
	wakes.WakeTyping(roomA.String())
	require.Len(t, a, 1)
	require.Equal(t, app.WakeTyping, <-a, "typing alone leaves the snapshot current")
	require.Empty(t, b, "typing in room A does not wake a sync of room B")
	wakes.WakeTyping(roomA.String())
	wakes.broadcast(roomA.String())
	require.Len(t, a, 1)
	require.Equal(t, app.WakeRooms, <-a, "a pending typing hint does not absorb a stream change")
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
	_, err = store.ReadConversationSync(ctx, app.ConversationSyncRead{Limit: 10})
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

// A presence or show-online change wakes the actor's own waiting syncs and the syncs of every peer sharing a
// conversation with it, so they return the new state at once instead of at their long-poll timeout. A sync
// with no shared conversation is not woken.
func TestPresenceChangesWakeSharedConversationSyncs(t *testing.T) {
	pool, _, _ := matrixDeliveryFixture(t, deploymentconfig.DefaultCorePolicy())
	store := registeredStore(t, pgscope.New(pool))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	actor, _ := modelUser(t, pool)
	peer, _ := modelUser(t, pool)
	stranger, _ := modelUser(t, pool)
	shared := wakeConversationRoom(t, pool, actor, peer)
	unrelated := wakeConversationRoom(t, pool, peer, stranger)

	wakes := NewNativeStreamWakes(pgscope.New(pool), zap.NewNop())
	own, watchOwn, cancelOwn := wakes.SubscribeActor(actor)
	defer cancelOwn()
	peers, watchPeer, cancelPeer := wakes.SubscribeActor(peer)
	defer cancelPeer()
	other, watchOther, cancelOther := wakes.SubscribeActor(stranger)
	defer cancelOther()
	// The actor's own sync watches no room, so only the hint keyed by the actor itself can wake it.
	watchOwn(nil)
	watchPeer([]app.ConversationSyncRoom{{ID: shared}, {ID: unrelated}})
	watchOther([]app.ConversationSyncRoom{{ID: unrelated}})
	go wakes.Run(ctx)
	for _, wake := range []<-chan app.SyncWake{own, peers, other} {
		awaitWake(t, wake, app.WakeAccess, "connect broadcast")
	}

	actorCtx := app.WithMessageIdentity(app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor}),
		app.MessageIdentity{DeviceID: "presence-device", Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession})
	require.NoError(t, store.SetMatrixPresence(actorCtx, "online", "In a workshop", time.Second))
	awaitWake(t, own, app.WakeAccess, "the actor's own sync after a status change")
	awaitWake(t, peers, app.WakeRooms, "a peer's sync after a status change")
	require.Empty(t, other, "a sync without a shared conversation is not woken")

	require.NoError(t, store.SetMatrixPreference(actorCtx, "chat_presence", []byte(`{"show_online":false}`)))
	awaitWake(t, own, app.WakeAccess, "the actor's own sync after hiding presence")
	awaitWake(t, peers, app.WakeRooms, "a peer's sync after hiding presence")
	require.Empty(t, other, "a sync without a shared conversation is not woken")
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
