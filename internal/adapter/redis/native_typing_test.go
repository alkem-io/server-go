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

	"github.com/alkem-io/server-go/internal/config"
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

	got, err := typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	require.NoError(t, err)
	assert.ElementsMatch(t, []uuid.UUID{a, b}, got[room])
	time.Sleep(time.Until(before.Add(1100 * time.Millisecond)))
	got, err = typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{a}, got[room], "an expired typist is gone")
	ttl, err := rdb.PTTL(ctx, typingKey(room)).Result()
	require.NoError(t, err)
	assert.Greater(t, ttl, 30*time.Minute, "a shorter typist never shortens the room's lifetime")
	require.NoError(t, typing.Set(ctx, room, b, time.Now().Add(time.Hour), true))
	woke(1, "an actor whose typing expired starts again")

	require.NoError(t, typing.Clear(ctx, room, a))
	woke(1, "a typist stopping wakes its room")
	require.True(t, expiry(a).IsZero(), "a cleared typist has no expiry")
	got, err = typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{b}, got[room], "a cleared typist is gone")
}

// A write and its publish are one transaction: when Redis refuses the publish, here by an ACL, the write does not
// happen either, so the start or stop is still there for a retry to make and announce.
func TestTypingWriteAndPublishAreOneTransaction(t *testing.T) {
	_, rdb := newTestStore(t, 2*time.Minute) // only the client is used
	ctx := context.Background()
	user := "typing-no-publish-" + uuid.NewString()
	require.NoError(t, rdb.Do(ctx, "ACL", "SETUSER", user, "on", "nopass", "~*", "&*", "+@all", "-publish").Err())
	t.Cleanup(func() { _ = rdb.Do(context.Background(), "ACL", "DELUSER", user).Err() })
	refusing := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr(), Username: user, Password: "unused"})
	t.Cleanup(func() { _ = refusing.Close() })
	typing, refused := NewTyping(rdb, time.Minute), NewTyping(refusing, time.Minute)
	room, actor := uuid.New(), uuid.New()
	t.Cleanup(func() { _ = rdb.Del(context.Background(), typingKey(room)).Err() })
	typists := func() []uuid.UUID {
		t.Helper()
		got, err := typing.Typists(ctx, []uuid.UUID{room}, time.Now())
		require.NoError(t, err)
		return got[room]
	}

	require.Error(t, refused.Set(ctx, room, actor, time.Now().Add(time.Hour), true))
	require.Empty(t, typists(), "a start whose publish is refused writes nothing")
	require.NoError(t, typing.Set(ctx, room, actor, time.Now().Add(time.Hour), true))
	require.Error(t, refused.Clear(ctx, room, actor))
	require.Equal(t, []uuid.UUID{actor}, typists(), "a stop whose publish is refused leaves the typist")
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
	corrupt := uuid.New()
	require.NoError(t, rdb.HSet(ctx, typingKey(room), corrupt.String(), "soon").Err())
	_, err = typing.Typists(ctx, []uuid.UUID{room}, time.Now())
	assert.Error(t, err)
	_, err = typing.Expiry(ctx, room, corrupt)
	assert.Error(t, err)
}
