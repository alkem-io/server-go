package redis

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSessionStoreReportsTheRedisExpiryWithoutPersistingIt(t *testing.T) {
	store, client := newTestStore(t, time.Hour)
	for _, absolute := range []time.Duration{24 * time.Hour, 10 * time.Minute} {
		sess := testSession(absolute)
		sess.ValidUntil = time.Now().Add(7 * 24 * time.Hour)
		sid, err := store.Create(t.Context(), sess)
		require.NoError(t, err)
		t.Cleanup(func() { client.Del(t.Context(), keyPrefix+sid) })
		payload, err := client.Get(t.Context(), keyPrefix+sid).Result()
		require.NoError(t, err)
		require.NotContains(t, payload, "ValidUntil")
		require.NotContains(t, payload, "valid_until")
		got, err := store.Get(t.Context(), sid)
		require.NoError(t, err)
		expected := time.UnixMilli(client.PExpireTime(t.Context(), keyPrefix+sid).Val().Milliseconds()).UTC()
		if ceiling := time.Unix(sess.AbsoluteExpiresAt, 0).UTC(); ceiling.Before(expected) {
			expected = ceiling
		}
		require.Equal(t, expected, got.ValidUntil)
		require.NotEqual(t, sess.ValidUntil, got.ValidUntil)
	}
}

func TestSessionReadRefusesCorruptOrUnboundedRecords(t *testing.T) {
	store, client := newTestStore(t, time.Hour)
	for _, value := range []string{`[]`, `{"alkemio_actor_id":5}`, `{"expires_at":"broken"}`} {
		sid, err := store.Create(t.Context(), testSession(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { client.Del(t.Context(), keyPrefix+sid) })
		require.NoError(t, client.Set(t.Context(), keyPrefix+sid, value, time.Hour).Err())
		got, err := store.Get(t.Context(), sid)
		require.Error(t, err)
		require.Nil(t, got, "cache corruption cannot produce a partial session")
	}
	sid, err := store.Create(t.Context(), testSession(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { client.Del(t.Context(), keyPrefix+sid) })
	require.NoError(t, client.Persist(t.Context(), keyPrefix+sid).Err())
	got, err := store.Get(t.Context(), sid)
	require.ErrorContains(t, err, "session has no expiry")
	require.Nil(t, got, "an unbounded cache entry is not an unbounded platform session")
}
