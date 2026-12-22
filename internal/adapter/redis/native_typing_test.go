package redis

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

// typingWakes watches the room's published typing changes; the check it returns expects exactly n more. It returns once
// its own subscription has received a probe room. Counting the channel's subscribers would also count an earlier
// test's subscription that is still closing.
func typingWakes(ctx context.Context, t *testing.T, rdb *goredis.Client, room uuid.UUID) func(n int, what string) {
	wakes, live, probe := make(chan struct{}, 16), make(chan struct{}, 1), uuid.New()
	go RunTypingWakes(ctx, rdb, func(changed uuid.UUID) {
		switch changed { // only this helper's rooms are named; other tests may share the server
		case room:
			wakes <- struct{}{}
		case probe:
			select {
			case live <- struct{}{}:
			default:
			}
		}
	}, zap.NewNop())
	require.Eventually(t, func() bool {
		if rdb.Publish(ctx, typingChannel, probe.String()).Err() != nil {
			return false
		}
		select {
		case <-live:
			return true
		case <-time.After(20 * time.Millisecond):
			return false
		}
	}, 5*time.Second, 10*time.Millisecond, "the typing subscription is live before the first publish")
	return func(n int, what string) {
		t.Helper()
		for range n {
			select {
			case <-wakes:
			case <-time.After(5 * time.Second):
				t.Fatal(what)
			}
		}
		select {
		case <-wakes:
			t.Fatal(what + ": no other wake")
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// Typing is ephemeral: current typists until their expiry. A write that announces publishes its room in the same
// transaction; any other write publishes nothing.
func TestTypingStoreSetsExpiresClearsAndWakes(t *testing.T) {
	_, rdb := newTestStore(t, 2*time.Minute) // only the client is used
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	typing := NewTyping(rdb, time.Minute)
	room, a, b := uuid.New(), uuid.New(), uuid.New()
	woke := typingWakes(ctx, t, rdb, room)

	t.Cleanup(func() { _ = rdb.Del(context.Background(), typingKey(room)).Err() })
	expiry := func(actor uuid.UUID) time.Time {
		t.Helper()
		at, err := typing.Expiries(ctx, room, actor)
		require.NoError(t, err)
		return at["D"]
	}
	require.True(t, expiry(a).IsZero(), "an actor with no entry has no expiry")
	before := time.Now()
	require.NoError(t, typing.Set(ctx, room, a, "D", before.Add(time.Hour), true))
	require.Equal(t, before.Add(time.Hour).UnixMilli(), expiry(a).UnixMilli())
	require.NoError(t, typing.Set(ctx, room, b, "D", before.Add(time.Second), true))
	woke(2, "each actor starting to type wakes its room")
	require.NoError(t, typing.Set(ctx, room, a, "D", before.Add(2*time.Hour), false))
	woke(0, "a renewal wakes no one")
	require.Equal(t, before.Add(2*time.Hour).UnixMilli(), expiry(a).UnixMilli(), "a renewal extends the expiry")

	got, until, err := typing.Typists(ctx, []uuid.UUID{room}, before) // as of the writes, free of wake latency
	require.NoError(t, err)
	assert.ElementsMatch(t, []uuid.UUID{a, b}, got[room])
	assert.Equal(t, before.Add(time.Second).UnixMilli(), until.UnixMilli(), "the earliest typist expiry is named")
	time.Sleep(time.Until(before.Add(1100 * time.Millisecond)))
	got, until, err = typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{a}, got[room], "an expired typist is gone")
	assert.Equal(t, before.Add(2*time.Hour).UnixMilli(), until.UnixMilli(), "and so is its expiry")
	ttl, err := rdb.PTTL(ctx, typingKey(room)).Result()
	require.NoError(t, err)
	assert.Greater(t, ttl, 30*time.Minute, "a shorter typist never shortens the room's lifetime")
	require.NoError(t, typing.Set(ctx, room, b, "D", time.Now().Add(time.Hour), true))
	woke(1, "an actor whose typing expired starts again")

	require.NoError(t, typing.Clear(ctx, room, a, "D", true))
	woke(1, "a typist stopping wakes its room")
	require.True(t, expiry(a).IsZero(), "a cleared typist has no expiry")
	got, _, err = typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{b}, got[room], "a cleared typist is gone")
	require.NoError(t, typing.Clear(ctx, room, b, "D", true))
	_, until, err = typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	require.NoError(t, err)
	assert.True(t, until.IsZero(), "nobody typing has no expiry")
}

type allowedTyping struct{}

func (allowedTyping) TypingPolicy(context.Context, uuid.UUID) (app.NativeTypingPolicy, error) {
	return app.NativeTypingPolicy{Allowed: true, TimeoutDefault: 30 * time.Second, TimeoutMax: 2 * time.Minute}, nil
}

// Typing is per device: a user shows once while any of their devices types, a device's stop clears only that device,
// and each flip of the user's showing publishes the room once.
func TestTypingIsPerDevice(t *testing.T) {
	_, rdb := newTestStore(t, 2*time.Minute) // only the client is used
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := NewTyping(rdb, time.Minute)
	service := &app.NativeTypingService{Repository: allowedTyping{}, Store: store}
	room, user := uuid.New(), uuid.New()
	t.Cleanup(func() { _ = rdb.Del(context.Background(), typingKey(room)).Err() })
	woke := typingWakes(ctx, t, rdb, room)
	set := func(device string, typing bool) {
		t.Helper()
		session := app.WithActor(ctx, app.ActorContext{Requester: user, Effective: user})
		session = app.WithMessageIdentity(session, app.MessageIdentity{Authority: app.MessageAuthorityBearer, DeviceID: device,
			Transport: app.MessageTransportMatrix, GrantRef: &app.DeviceGrantRef{ClientID: "element", ConsentRequestID: uuid.New()}})
		require.NoError(t, service.SetTyping(session, app.SetTypingInput{RoomID: room, Typing: typing}))
	}
	typists := func() []uuid.UUID {
		t.Helper()
		got, _, err := store.Typists(ctx, []uuid.UUID{room}, time.Now())
		require.NoError(t, err)
		return got[room]
	}

	set("A", true)
	woke(1, "the user's first typing device shows them")
	set("B", false)
	woke(0, "a stop by a device that is not typing publishes nothing")
	require.Equal(t, []uuid.UUID{user}, typists(), "and the user still shows")
	set("B", true)
	woke(0, "a second device of a user already shown publishes nothing")
	require.Equal(t, []uuid.UUID{user}, typists(), "a user typing on two devices shows once")
	set("A", false)
	woke(0, "a device stopping while another types publishes nothing")
	require.Equal(t, []uuid.UUID{user}, typists(), "and the user still shows")
	set("B", false)
	woke(1, "the user's last typing device stopping drops them")
	require.Empty(t, typists())
}

// Corrupt typing entries surface as errors, never as silently skipped typists or rooms.
func TestTypingStoreRefusesCorruptEntries(t *testing.T) {
	_, rdb := newTestStore(t, 2*time.Minute) // only the client is used
	ctx := context.Background()
	typing := NewTyping(rdb, time.Minute)
	room, corrupt := uuid.New(), uuid.New()
	t.Cleanup(func() { _ = rdb.Del(context.Background(), typingKey(room)).Err() })
	refused := func(field, until string) {
		t.Helper()
		require.NoError(t, rdb.Del(ctx, typingKey(room)).Err())
		require.NoError(t, rdb.HSet(ctx, typingKey(room), field, until).Err())
		_, _, err := typing.Typists(ctx, []uuid.UUID{room}, time.Now())
		assert.Error(t, err, field)
		_, err = typing.Expiries(ctx, room, corrupt)
		assert.Error(t, err, field)
	}
	later := strconv.FormatInt(time.Now().Add(time.Hour).UnixMilli(), 10)
	refused("not-a-uuid/D", later)
	refused(corrupt.String(), later) // a field without a device
	refused(corrupt.String()+"/D", "soon")
}
