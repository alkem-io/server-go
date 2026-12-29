package redis

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/session"
)

func newTestStore(t *testing.T, idle time.Duration) (*Store, *goredis.Client) {
	addr := config.IntegrationRedisAddr()
	require.NotEmpty(t, addr, "REDIS_ADDR required")
	rdb := goredis.NewClient(&goredis.Options{Addr: addr})
	ctx := context.Background()
	require.NoError(t, rdb.Ping(ctx).Err(), "redis not reachable")
	t.Cleanup(func() { _ = rdb.Close() })
	return NewStore(rdb, idle, idle), rdb
}

func testSession(absoluteIn time.Duration) *session.Session {
	now := time.Now().Unix()
	return &session.Session{
		Sub: uuid.New(), ActorID: uuid.New(),
		AccessToken: "at-secret", IDToken: "idt", RefreshToken: "rt-secret",
		ExpiresAt:         now + 600,
		AbsoluteExpiresAt: now + int64(absoluteIn/time.Second),
		CreatedAt:         now,
		ClientID:          "alkemio-web-go",
	}
}

func TestScrubRevokesIndexedAndOlderBrowserSessions(t *testing.T) {
	store, rdb := newTestStore(t, time.Hour)
	ctx := t.Context()
	actor := testSession(time.Hour)
	foreign := testSession(time.Hour)
	first, err := store.Create(ctx, actor)
	require.NoError(t, err)
	second, err := store.Create(ctx, actor)
	require.NoError(t, err)
	other, err := store.Create(ctx, foreign)
	require.NoError(t, err)
	legacy := uuid.NewString()
	raw, err := (payload{actor}).MarshalBinary()
	require.NoError(t, err)
	require.NoError(t, rdb.Set(ctx, keyPrefix+legacy, raw, time.Hour).Err())
	for range 2 {
		require.NoError(t, RevokeSubjectSessions(ctx, rdb, actor.Sub, time.Hour))
	}
	for _, sid := range []string{first, second, legacy} {
		_, err := store.Get(ctx, sid)
		var terminated *session.TerminatedError
		require.ErrorAs(t, err, &terminated)
		require.Equal(t, "account_deleted", terminated.Reason)
	}
	current, err := store.Get(ctx, other)
	require.NoError(t, err)
	require.Equal(t, foreign.ActorID, current.ActorID)
}

// Session store invariants: round-trip fidelity, TTL = min(idle, absolute
// remaining), renewal updates expiry, tombstones read as terminated.
//
//nolint:gocyclo // linear scenario script (checkpoint_test precedent)
func TestSessionStore(t *testing.T) {
	const idle = 60 * time.Second
	store, rdb := newTestStore(t, idle)
	ctx := context.Background()

	// Round-trip + idle-bounded TTL (absolute far away ⇒ TTL ≈ idle).
	sess := testSession(24 * time.Hour)
	sid, err := store.Create(ctx, sess)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { rdb.Del(ctx, keyPrefix+sid) })
	got, err := store.Get(ctx, sid)
	if err != nil || got.Sub != sess.Sub || got.RefreshToken != sess.RefreshToken {
		t.Fatalf("round-trip: %v %+v", err, got)
	}
	ttl := rdb.TTL(ctx, keyPrefix+sid).Val()
	if ttl <= idle-5*time.Second || ttl > idle {
		t.Fatalf("TTL %v, want ≈ idle %v", ttl, idle)
	}

	// Absolute-bounded TTL: ceiling closer than the idle window.
	short := testSession(10 * time.Second)
	sidShort, err := store.Create(ctx, short)
	if err != nil {
		t.Fatalf("create short: %v", err)
	}
	t.Cleanup(func() { rdb.Del(ctx, keyPrefix+sidShort) })
	if ttl := rdb.TTL(ctx, keyPrefix+sidShort).Val(); ttl > 10*time.Second {
		t.Fatalf("TTL %v exceeds absolute remaining 10s", ttl)
	}

	// Renewal (R16): Update re-stamps last_extended_at and recomputes TTL.
	sess.LastExtendedAt = time.Now().Unix()
	if err := store.Update(ctx, sid, sess); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got, _ := store.Get(ctx, sid); got.LastExtendedAt != sess.LastExtendedAt {
		t.Fatalf("renewal not persisted: %+v", got)
	}

	// Tombstone: Destroy leaves an explicit termination, never a miss.
	if err := store.Destroy(ctx, sid, "logout"); err != nil {
		t.Fatalf("destroy: %v", err)
	}
	_, err = store.Get(ctx, sid)
	var term *session.TerminatedError
	if !errors.As(err, &term) || term.Reason != "logout" {
		t.Fatalf("want TerminatedError(logout), got %v", err)
	}
	if ttl := rdb.TTL(ctx, keyPrefix+sid).Val(); ttl > tombstoneTTL {
		t.Fatalf("tombstone TTL %v exceeds %v", ttl, tombstoneTTL)
	}

	// Unknown sid: domain.ErrNotFound (chain falls through to anonymous).
	if _, err := store.Get(ctx, "does-not-exist"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

// Update replaces a live session and nothing else: it keeps the idle-bounded TTL, never creates a key for a sid that
// expired or never existed, and never overwrites a tombstone, so a request that raced a logout cannot undo it.
func TestUpdateReplacesOnlyALiveSession(t *testing.T) {
	const idle = 60 * time.Second
	store, rdb := newTestStore(t, idle)
	ctx := context.Background()

	sess := testSession(24 * time.Hour)
	sid, err := store.Create(ctx, sess)
	require.NoError(t, err)
	t.Cleanup(func() { rdb.Del(ctx, keyPrefix+sid) })
	sess.LastRefreshedAt = 2
	require.NoError(t, store.Update(ctx, sid, sess))
	got, err := store.Get(ctx, sid)
	require.NoError(t, err)
	require.Equal(t, int64(2), got.LastRefreshedAt)
	ttl := rdb.TTL(ctx, keyPrefix+sid).Val()
	require.True(t, ttl > idle-5*time.Second && ttl <= idle, "TTL %v, want about the idle window", ttl)

	missing := "never-existed-" + uuid.NewString()
	t.Cleanup(func() { rdb.Del(ctx, keyPrefix+missing) })
	require.ErrorIs(t, store.Update(ctx, missing, sess), domain.ErrNotFound)
	require.Zero(t, rdb.Exists(ctx, keyPrefix+missing).Val(), "Update must never create a session")

	require.NoError(t, store.Destroy(ctx, sid, "logout"))
	err = store.Update(ctx, sid, sess)
	var term *session.TerminatedError
	require.ErrorAs(t, err, &term)
	require.Equal(t, "logout", term.Reason)
	_, err = store.Get(ctx, sid)
	require.ErrorAs(t, err, &term, "the session stays destroyed")
	require.LessOrEqual(t, rdb.TTL(ctx, keyPrefix+sid).Val(), tombstoneTTL, "the tombstone keeps its own TTL")
}

// Update decodes the stored record the way Get does, and anything that is not a record is an error left as it is: a
// JSON value of another shape (an array, a string, a number), an object whose fields have the wrong types, text that is
// not JSON. None of them is taken for a live session to overwrite.
func TestUpdateRefusesARecordItCannotDecode(t *testing.T) {
	store, rdb := newTestStore(t, 30*time.Second)
	ctx := context.Background()
	cases := map[string]string{
		"an unterminated object":       `{"sub":`,
		"not json":                     "not json",
		"an array":                     "[]",
		"a string":                     `"session"`,
		"a number":                     "7",
		"an object of the wrong types": `{"sub":5}`,
		"an actor id that is a number": `{"alkemio_actor_id":5}`,
		"an expiry that is text":       `{"expires_at":"broken"}`,
		"a tombstone of another shape": `{"terminated_at":1,"terminated_reason":5}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			sid := "corrupt-" + uuid.NewString()
			require.NoError(t, rdb.Set(ctx, keyPrefix+sid, raw, time.Minute).Err())
			t.Cleanup(func() { rdb.Del(ctx, keyPrefix+sid) })
			got, getErr := store.Get(ctx, sid)
			require.Nil(t, got)
			require.ErrorContains(t, getErr, "session decode", "Get and Update must agree that this is not a record")
			updateErr := store.Update(ctx, sid, testSession(time.Hour))
			require.EqualError(t, updateErr, getErr.Error())
			require.Equal(t, raw, rdb.Get(ctx, keyPrefix+sid).Val())
		})
	}
}

func TestSessionRecordAcceptsGuestAndProviderShapes(t *testing.T) {
	store, rdb := newTestStore(t, time.Minute)
	store.guestIdleTTL = 2 * time.Minute
	ctx := context.Background()
	guest := testSession(time.Hour)
	guest.Sub, guest.AccessToken, guest.IDToken, guest.RefreshToken, guest.ClientID = uuid.Nil, "", "", "", ""
	guest.AMR = []string{"share-link"}
	provider := testSession(time.Hour)
	provider.RefreshToken = ""
	for name, sess := range map[string]*session.Session{"guest": guest, "provider without optional claims": provider} {
		t.Run(name, func(t *testing.T) {
			sid, err := store.Create(ctx, sess)
			require.NoError(t, err)
			t.Cleanup(func() { rdb.Del(ctx, keyPrefix+sid) })
			idle := time.Minute
			if sess.Sub == uuid.Nil {
				idle = 2 * time.Minute
			}
			require.InDelta(t, idle.Seconds(), rdb.PTTL(ctx, keyPrefix+sid).Val().Seconds(), 1)
			got, err := store.Get(ctx, sid)
			require.NoError(t, err)
			sess.ValidUntil = time.UnixMilli(rdb.PExpireTime(ctx, keyPrefix+sid).Val().Milliseconds()).UTC()
			require.Equal(t, sess, got)
			sess.LastExtendedAt = time.Now().Unix()
			require.NoError(t, store.Update(ctx, sid, sess))
			require.InDelta(t, idle.Seconds(), rdb.PTTL(ctx, keyPrefix+sid).Val().Seconds(), 1)
			got, err = store.Get(ctx, sid)
			require.NoError(t, err)
			sess.ValidUntil = time.UnixMilli(rdb.PExpireTime(ctx, keyPrefix+sid).Val().Milliseconds()).UTC()
			require.Equal(t, sess, got)
		})
	}
}

// changeBefore runs a hook once per attempt just before Update's swap reaches the server, standing in for the Destroy or
// the other Update that lands between Update's read and its swap.
type changeBefore struct {
	mu     sync.Mutex
	before func(attempt int)
	swaps  int
}

func (c *changeBefore) DialHook(next goredis.DialHook) goredis.DialHook { return next }
func (c *changeBefore) ProcessPipelineHook(next goredis.ProcessPipelineHook) goredis.ProcessPipelineHook {
	return next
}
func (c *changeBefore) ProcessHook(next goredis.ProcessHook) goredis.ProcessHook {
	return func(ctx context.Context, cmd goredis.Cmder) error {
		if name := cmd.Name(); name == "evalsha" || name == "eval" {
			c.mu.Lock()
			c.swaps++
			attempt := c.swaps
			c.mu.Unlock()
			c.before(attempt)
		}
		return next(ctx, cmd)
	}
}

// A record that changes between Update's read and its swap is read again: a Destroy in that gap still wins, another
// Update in that gap is simply overwritten by the retry, and a record that never stops changing is read until the
// caller's context ends, which is an error, not a write.
func TestUpdateReadsAgainWhenTheRecordChangesBeforeTheSwap(t *testing.T) {
	store, rdb := newTestStore(t, time.Minute)
	ctx := context.Background()
	raw := goredis.NewClient(rdb.Options())
	t.Cleanup(func() { _ = raw.Close() })
	hook := &changeBefore{}
	rdb.AddHook(hook)

	newSession := func(t *testing.T) (string, *session.Session) {
		sess := testSession(time.Hour)
		sid, err := store.Create(ctx, sess)
		require.NoError(t, err)
		t.Cleanup(func() { rdb.Del(ctx, keyPrefix+sid) })
		return sid, sess
	}

	t.Run("a Destroy in the gap wins", func(t *testing.T) {
		sid, sess := newSession(t)
		hook.swaps = 0
		hook.before = func(int) { require.NoError(t, NewStore(raw, time.Minute, time.Minute).Destroy(ctx, sid, "logout")) }
		var term *session.TerminatedError
		require.ErrorAs(t, store.Update(ctx, sid, sess), &term)
		_, err := store.Get(ctx, sid)
		require.ErrorAs(t, err, &term, "the session stays destroyed")
	})

	t.Run("another Update in the gap is overwritten by the retry", func(t *testing.T) {
		sid, sess := newSession(t)
		hook.swaps = 0
		hook.before = func(attempt int) {
			if attempt == 1 {
				other := *sess
				other.LastRefreshedAt = 9
				require.NoError(t, NewStore(raw, time.Minute, time.Minute).Update(ctx, sid, &other))
			}
		}
		sess.LastRefreshedAt = 3
		require.NoError(t, store.Update(ctx, sid, sess))
		got, err := store.Get(ctx, sid)
		require.NoError(t, err)
		require.Equal(t, int64(3), got.LastRefreshedAt)
	})

	t.Run("a record that never settles ends with the caller's context and is not overwritten", func(t *testing.T) {
		sid, sess := newSession(t)
		hook.swaps = 0
		request, cancel := context.WithCancel(ctx)
		defer cancel()
		hook.before = func(attempt int) {
			other := *sess
			other.LastRefreshedAt = 100 + int64(attempt)
			require.NoError(t, raw.Set(ctx, keyPrefix+sid, payload{&other}, time.Minute).Err())
			if attempt == 10 {
				cancel()
			}
		}
		sess.LastRefreshedAt = 3
		require.ErrorIs(t, store.Update(request, sid, sess), context.Canceled)
		require.GreaterOrEqual(t, hook.swaps, 10, "every lost swap is read again until the request ends")
		got, err := store.Get(ctx, sid)
		require.NoError(t, err)
		require.NotEqual(t, int64(3), got.LastRefreshedAt, "an Update that lost every attempt wrote nothing")
	})
}

// Concurrent renewals of one session, as from many tabs at once, all succeed: a lost swap reads again.
func TestConcurrentRenewalsOfOneSessionAllSucceed(t *testing.T) {
	store, rdb := newTestStore(t, time.Minute)
	ctx := t.Context()
	sid, err := store.Create(ctx, testSession(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { rdb.Del(context.Background(), keyPrefix+sid) })
	start := time.Now().Unix()
	errs := make(chan error, 20)
	var renewals sync.WaitGroup
	for i := range 20 {
		renewals.Go(func() { errs <- store.Renew(ctx, sid, start+int64(i)) })
	}
	renewals.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	got, err := store.Get(ctx, sid)
	require.NoError(t, err)
	require.Equal(t, start+19, got.LastExtendedAt, "the latest activity wins whatever order the swaps landed in")
}

// failSwap makes the compare-and-swap command fail, as a Redis outage between Update's read and its swap would.
type failSwap struct{}

func (failSwap) DialHook(next goredis.DialHook) goredis.DialHook { return next }
func (failSwap) ProcessPipelineHook(next goredis.ProcessPipelineHook) goredis.ProcessPipelineHook {
	return next
}
func (failSwap) ProcessHook(next goredis.ProcessHook) goredis.ProcessHook {
	return func(ctx context.Context, cmd goredis.Cmder) error {
		if name := cmd.Name(); name == "evalsha" || name == "eval" {
			return errors.New("redis unavailable")
		}
		return next(ctx, cmd)
	}
}

// An unreachable Redis is an error the callers treat as an outage (503, cookie kept), never as a missing or destroyed
// session (401, cookie cleared): a failed read, a failed swap and a closed client are all plain errors.
func TestRedisFailuresAreOutagesNotAMissingSession(t *testing.T) {
	store, rdb := newTestStore(t, time.Minute)
	ctx := context.Background()
	sess := testSession(time.Hour)
	sid, err := store.Create(ctx, sess)
	require.NoError(t, err)
	t.Cleanup(func() { rdb.Del(ctx, keyPrefix+sid) })

	notGone := func(t *testing.T, err error) {
		var term *session.TerminatedError
		require.Error(t, err)
		require.NotErrorIs(t, err, domain.ErrNotFound)
		require.False(t, errors.As(err, &term))
	}

	rdb.AddHook(failSwap{})
	notGone(t, store.Update(ctx, sid, sess))

	closed := goredis.NewClient(rdb.Options())
	require.NoError(t, closed.Close())
	dead := NewStore(closed, time.Minute, time.Minute)
	_, err = dead.Get(ctx, sid)
	notGone(t, err)
	notGone(t, dead.Update(ctx, sid, sess))
}

// Destroy wins every race with Update: however the two interleave on the server, the session ends destroyed.
func TestDestroyWinsAgainstConcurrentUpdates(t *testing.T) {
	store, rdb := newTestStore(t, time.Minute)
	ctx := context.Background()
	for range 50 {
		sess := testSession(time.Hour)
		sid, err := store.Create(ctx, sess)
		require.NoError(t, err)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for range 25 {
					_ = store.Update(ctx, sid, sess)
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			assert.NoError(t, store.Destroy(ctx, sid, "logout"))
		}()
		close(start)
		wg.Wait()
		_, err = store.Get(ctx, sid)
		var term *session.TerminatedError
		require.ErrorAs(t, err, &term, "a racing Update resurrected a destroyed session")
		rdb.Del(ctx, keyPrefix+sid)
	}
}
