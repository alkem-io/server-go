package redis

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Typing is ephemeral — current typists until their expiry, a change log that names a room on every
// write and again when a typist expires, and a wake naming the room on every change.
func TestTypingStoreSetsExpiresClearsAndWakes(t *testing.T) {
	_, rdb := newTestStore(t, 2*time.Minute) // only the client is used
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	typing := NewTyping(rdb, time.Minute)
	room, a, b := uuid.New(), uuid.New(), uuid.New()
	wake := make(chan struct{}, 2)
	go RunTypingWakes(ctx, rdb, func(changed string) {
		if changed == room.String() { // only the changed room is named; other tests may share the server
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}, zap.NewNop())
	time.Sleep(100 * time.Millisecond) // the subscription is live before the first publish

	t.Cleanup(func() { _ = rdb.Del(context.Background(), typingKey(room)).Err() })
	before := time.Now()
	require.NoError(t, typing.Set(ctx, room, a, before.Add(time.Hour)))
	require.NoError(t, typing.Set(ctx, room, b, before.Add(300*time.Millisecond)))
	for range 2 {
		select {
		case <-wake:
		case <-time.After(5 * time.Second):
			t.Fatal("each typing change wakes its room")
		}
	}

	now := time.Now()
	got, err := typing.Typists(ctx, []uuid.UUID{room}, now)
	require.NoError(t, err)
	assert.ElementsMatch(t, []uuid.UUID{a, b}, got[room])
	changed, complete, err := typing.Changed(ctx, before.Add(-time.Second), now)
	require.NoError(t, err)
	assert.True(t, complete)
	assert.Contains(t, changed, room)
	changed, _, err = typing.Changed(ctx, now, now)
	require.NoError(t, err)
	assert.NotContains(t, changed, room, "nothing changed in an empty interval")
	_, complete, err = typing.Changed(ctx, now.Add(-2*time.Minute), now)
	require.NoError(t, err)
	assert.False(t, complete, "a gap beyond the retained log asks for a full re-read")

	later := before.Add(400 * time.Millisecond)
	got, err = typing.Typists(ctx, []uuid.UUID{room}, later)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{a}, got[room], "an expired typist is gone")
	changed, _, err = typing.Changed(ctx, now, later)
	require.NoError(t, err)
	assert.Contains(t, changed, room, "an expiry is a change at its time")
	ttl, err := rdb.PTTL(ctx, typingKey(room)).Result()
	require.NoError(t, err)
	assert.Greater(t, ttl, 30*time.Minute, "a shorter typist never shortens the room's lifetime")

	require.NoError(t, typing.Clear(ctx, room, a))
	got, err = typing.Typists(ctx, []uuid.UUID{room}, later)
	require.NoError(t, err)
	assert.Empty(t, got[room], "a cleared typist is gone")
}

// Corrupt typing entries surface as errors, never as silently skipped typists or rooms.
func TestTypingStoreRefusesCorruptEntries(t *testing.T) {
	_, rdb := newTestStore(t, 2*time.Minute) // only the client is used
	ctx := context.Background()
	typing := NewTyping(rdb, time.Minute)
	room := uuid.New()
	t.Cleanup(func() { _ = rdb.Del(context.Background(), typingKey(room)).Err() })
	require.NoError(t, rdb.HSet(ctx, typingKey(room), "not-a-uuid", time.Now().Add(time.Hour).UnixMilli()).Err())
	_, err := typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	assert.Error(t, err)
	require.NoError(t, rdb.Del(ctx, typingKey(room)).Err())
	require.NoError(t, rdb.HSet(ctx, typingKey(room), uuid.NewString(), "soon").Err())
	_, err = typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	assert.Error(t, err)

	now := time.Now()
	require.NoError(t, rdb.ZAdd(ctx, typingChanges, goredis.Z{Score: float64(now.UnixMilli()), Member: "garbage|1"}).Err())
	t.Cleanup(func() { _ = rdb.ZRem(context.Background(), typingChanges, "garbage|1").Err() })
	_, _, err = typing.Changed(ctx, now.Add(-time.Second), now.Add(time.Second))
	assert.Error(t, err)
}
