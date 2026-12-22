package redis

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Typing is ephemeral: current typists until their expiry. A start and a stop publish their room in the same
// transaction as the write; a renewal publishes nothing.
func TestTypingStoreSetsExpiresClearsAndWakes(t *testing.T) {
	_, rdb := newTestStore(t, 2*time.Minute) // only the client is used
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	typing := NewTyping(rdb, time.Minute)
	room, a, b := uuid.New(), uuid.New(), uuid.New()
	wakes := make(chan struct{}, 16)
	go RunTypingWakes(ctx, rdb, func(changed uuid.UUID) {
		if changed == room { // only the changed room is named; other tests may share the server
			wakes <- struct{}{}
		}
	}, zap.NewNop())
	time.Sleep(100 * time.Millisecond) // the subscription is live before the first publish
	woke := func(n int, what string) {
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

	t.Cleanup(func() { _ = rdb.Del(context.Background(), typingKey(room)).Err() })
	expiry := func(actor uuid.UUID) time.Time {
		t.Helper()
		at, err := typing.Expiry(ctx, room, actor)
		require.NoError(t, err)
		return at
	}
	require.True(t, expiry(a).IsZero(), "an actor with no entry has no expiry")
	before := time.Now()
	require.NoError(t, typing.Set(ctx, room, a, before.Add(time.Hour), true))
	require.Equal(t, before.Add(time.Hour).UnixMilli(), expiry(a).UnixMilli())
	require.NoError(t, typing.Set(ctx, room, b, before.Add(time.Second), true))
	woke(2, "each actor starting to type wakes its room")
	require.NoError(t, typing.Set(ctx, room, a, before.Add(2*time.Hour), false))
	woke(0, "a renewal wakes no one")
	require.Equal(t, before.Add(2*time.Hour).UnixMilli(), expiry(a).UnixMilli(), "a renewal extends the expiry")

	got, until, err := typing.Typists(ctx, []uuid.UUID{room}, time.Now())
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
	require.NoError(t, typing.Set(ctx, room, b, time.Now().Add(time.Hour), true))
	woke(1, "an actor whose typing expired starts again")

	require.NoError(t, typing.Clear(ctx, room, a))
	woke(1, "a typist stopping wakes its room")
	require.True(t, expiry(a).IsZero(), "a cleared typist has no expiry")
	got, _, err = typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{b}, got[room], "a cleared typist is gone")
	require.NoError(t, typing.Clear(ctx, room, b))
	_, until, err = typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	require.NoError(t, err)
	assert.True(t, until.IsZero(), "nobody typing has no expiry")
}

// Corrupt typing entries surface as errors, never as silently skipped typists or rooms.
func TestTypingStoreRefusesCorruptEntries(t *testing.T) {
	_, rdb := newTestStore(t, 2*time.Minute) // only the client is used
	ctx := context.Background()
	typing := NewTyping(rdb, time.Minute)
	room := uuid.New()
	t.Cleanup(func() { _ = rdb.Del(context.Background(), typingKey(room)).Err() })
	require.NoError(t, rdb.HSet(ctx, typingKey(room), "not-a-uuid", time.Now().Add(time.Hour).UnixMilli()).Err())
	_, _, err := typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	assert.Error(t, err)
	require.NoError(t, rdb.Del(ctx, typingKey(room)).Err())
	corrupt := uuid.New()
	require.NoError(t, rdb.HSet(ctx, typingKey(room), corrupt.String(), "soon").Err())
	_, _, err = typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	assert.Error(t, err)
	_, err = typing.Expiry(ctx, room, corrupt)
	assert.Error(t, err)
}
