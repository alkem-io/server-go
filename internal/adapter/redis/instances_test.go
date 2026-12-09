package redis

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/session"
)

func instanceFixture(t *testing.T) (*Store, *goredis.Client, *goredis.Client, string) {
	t.Helper()
	store, client := newTestStore(t, time.Minute)
	observer := goredis.NewClient(client.Options())
	sid, err := store.Create(t.Context(), testSession(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, observer.Del(context.Background(), keyPrefix+sid, instancesKey(sid)).Err())
		require.NoError(t, observer.Close())
	})
	return store, client, observer, sid
}

func requireInstanceResult(t *testing.T, port session.InstanceStore, sid string, instance uuid.UUID, limit int, idle time.Duration, want session.InstanceAdmission) {
	t.Helper()
	got, err := port.AdmitInstance(t.Context(), sid, instance, limit, idle)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func requireSameInstanceExpiry(t *testing.T, client *goredis.Client, sid string) {
	t.Helper()
	primary, err := client.Do(t.Context(), "PEXPIRETIME", keyPrefix+sid).Int64()
	require.NoError(t, err)
	instances, err := client.Do(t.Context(), "PEXPIRETIME", instancesKey(sid)).Int64()
	require.NoError(t, err)
	require.Positive(t, primary)
	require.Equal(t, primary, instances)
}

func TestInstanceAdmissionCapIsConcurrentNotCumulativeAndExistingIsIdempotent(t *testing.T) {
	store, _, raw, sid := instanceFixture(t)
	first, second, third := uuid.New(), uuid.New(), uuid.New()
	before, err := raw.Get(t.Context(), keyPrefix+sid).Bytes()
	require.NoError(t, err)
	requireInstanceResult(t, store, sid, first, 2, time.Minute, session.InstanceAdmitted)
	requireInstanceResult(t, store, sid, second, 2, time.Minute, session.InstanceAdmitted)
	requireInstanceResult(t, store, sid, third, 2, time.Minute, session.InstanceAtLimit)
	requireInstanceResult(t, store, sid, first, 2, time.Minute, session.InstanceAdmitted)
	require.EqualValues(t, 2, raw.HLen(t.Context(), keyPrefix+sid+":instances").Val())
	require.False(t, raw.HExists(t.Context(), instancesKey(sid), third.String()).Val())
	require.Equal(t, string(before), raw.Get(t.Context(), keyPrefix+sid).Val())
	requireSameInstanceExpiry(t, raw, sid)
	// Admission and refusal both keep metadata within the current session lifetime.
	require.NoError(t, raw.PExpire(t.Context(), keyPrefix+sid, 30*time.Second).Err())
	requireInstanceResult(t, store, sid, third, 2, time.Minute, session.InstanceAtLimit)
	requireSameInstanceExpiry(t, raw, sid)
	require.NoError(t, raw.PExpire(t.Context(), keyPrefix+sid, 20*time.Second).Err())
	requireInstanceResult(t, store, sid, first, 2, time.Minute, session.InstanceAdmitted)
	requireSameInstanceExpiry(t, raw, sid)
}

func TestInstanceAdmissionReclaimsIdleSlotsAndBoundsActivityRefresh(t *testing.T) {
	store, _, raw, sid := instanceFixture(t)
	first, second, replacement := uuid.New(), uuid.New(), uuid.New()
	idle := time.Hour
	requireInstanceResult(t, store, sid, first, 2, idle, session.InstanceAdmitted)
	requireInstanceResult(t, store, sid, second, 2, idle, session.InstanceAdmitted)
	initial, err := raw.HGet(t.Context(), instancesKey(sid), first.String()).Int64()
	require.NoError(t, err)
	withinQuarter := initial - idle.Milliseconds()/8
	require.NoError(t, raw.HSet(t.Context(), instancesKey(sid), first.String(), withinQuarter).Err())
	requireInstanceResult(t, store, sid, first, 2, idle, session.InstanceAdmitted)
	seen, err := raw.HGet(t.Context(), instancesKey(sid), first.String()).Int64()
	require.NoError(t, err)
	require.Equal(t, withinQuarter, seen, "an active instance cannot rewrite last_seen every request")
	oldQuarter := initial - idle.Milliseconds()/4 - 1000
	require.NoError(t, raw.HSet(t.Context(), instancesKey(sid), first.String(), oldQuarter).Err())
	requireInstanceResult(t, store, sid, first, 2, idle, session.InstanceAdmitted)
	seen, err = raw.HGet(t.Context(), instancesKey(sid), first.String()).Int64()
	require.NoError(t, err)
	require.Greater(t, seen, oldQuarter)
	require.NoError(t, raw.HSet(t.Context(), instancesKey(sid), first.String(), initial-idle.Milliseconds()-1000).Err())
	requireInstanceResult(t, store, sid, replacement, 2, idle, session.InstanceAdmitted)
	require.False(t, raw.HExists(t.Context(), instancesKey(sid), first.String()).Val())
	require.True(t, raw.HExists(t.Context(), instancesKey(sid), second.String()).Val())
	require.True(t, raw.HExists(t.Context(), instancesKey(sid), replacement.String()).Val())
	require.EqualValues(t, 2, raw.HLen(t.Context(), instancesKey(sid)).Val())
	requireSameInstanceExpiry(t, raw, sid)
}

func TestInstanceReleaseMakesRoomForSuccessiveTabs(t *testing.T) {
	store, _, raw, sid := instanceFixture(t)
	open := uuid.New()
	requireInstanceResult(t, store, sid, open, 2, time.Hour, session.InstanceAdmitted)
	for range 35 {
		tab := uuid.New()
		requireInstanceResult(t, store, sid, tab, 2, time.Hour, session.InstanceAdmitted)
		require.NoError(t, store.ReleaseInstance(t.Context(), sid, tab))
		require.NoError(t, store.ReleaseInstance(t.Context(), sid, tab))
	}
	require.Equal(t, []string{open.String()}, raw.HKeys(t.Context(), instancesKey(sid)).Val())
	requireSameInstanceExpiry(t, raw, sid)
}

func TestInstanceAdmissionLastSlotHasExactlyOneConcurrentWinner(t *testing.T) {
	store, _, raw, sid := instanceFixture(t)
	requireInstanceResult(t, store, sid, uuid.New(), 2, time.Hour, session.InstanceAdmitted)
	type admissionResult struct {
		state session.InstanceAdmission
		err   error
	}
	const callers = 12
	results := make(chan admissionResult, callers)
	start := make(chan struct{})
	var group sync.WaitGroup
	for range callers {
		group.Add(1)
		go func(ctx context.Context, instance uuid.UUID) {
			defer group.Done()
			<-start
			state, err := store.AdmitInstance(ctx, sid, instance, 2, time.Hour)
			results <- admissionResult{state: state, err: err}
		}(t.Context(), uuid.New())
	}
	close(start)
	group.Wait()
	close(results)
	admitted, limited := 0, 0
	for result := range results {
		require.NoError(t, result.err)
		switch result.state {
		case session.InstanceAdmitted:
			admitted++
		case session.InstanceAtLimit:
			limited++
		default:
			t.Fatalf("invalid admission outcome: %v", result.state)
		}
	}
	require.Equal(t, 1, admitted)
	require.Equal(t, callers-1, limited)
	require.EqualValues(t, 2, raw.HLen(t.Context(), instancesKey(sid)).Val())
}

func TestInstanceAdmissionDestroyClearsInstancesAndCannotReadmit(t *testing.T) {
	store, _, raw, sid := instanceFixture(t)
	requireInstanceResult(t, store, sid, uuid.New(), 1, time.Hour, session.InstanceAdmitted)
	require.NoError(t, store.Destroy(t.Context(), sid, "logout"))
	require.Zero(t, raw.Exists(t.Context(), instancesKey(sid)).Val())
	state, err := store.AdmitInstance(t.Context(), sid, uuid.New(), 1, time.Hour)
	var terminated *session.TerminatedError
	require.ErrorAs(t, err, &terminated)
	require.Equal(t, "logout", terminated.Reason)
	require.Zero(t, state)
	require.Zero(t, raw.Exists(t.Context(), instancesKey(sid)).Val())
}

func TestInstanceAdmissionUsesTheCanonicalRecordDecoder(t *testing.T) {
	for _, value := range []string{`[]`, `{"alkemio_actor_id":42}`, `{"terminated_at":1,"terminated_reason":5}`} {
		t.Run(value, func(t *testing.T) {
			store, _, raw, sid := instanceFixture(t)
			require.NoError(t, raw.Set(t.Context(), keyPrefix+sid, value, time.Minute).Err())
			_, getErr := store.Get(t.Context(), sid)
			require.Error(t, getErr)
			state, err := store.AdmitInstance(t.Context(), sid, uuid.New(), 1, time.Hour)
			require.EqualError(t, err, getErr.Error())
			require.Zero(t, state)
			require.Equal(t, value, raw.Get(t.Context(), keyPrefix+sid).Val())
			require.Zero(t, raw.Exists(t.Context(), instancesKey(sid)).Val())
		})
	}
	for _, guest := range []bool{true, false} {
		t.Run(map[bool]string{true: "guest", false: "provider without optional claims"}[guest], func(t *testing.T) {
			store, _, raw, sid := instanceFixture(t)
			live := testSession(time.Hour)
			live.RefreshToken, live.AMR = "", nil
			if guest {
				live.Sub, live.AccessToken, live.IDToken, live.ClientID = uuid.Nil, "", "", ""
			}
			require.NoError(t, raw.Set(t.Context(), keyPrefix+sid, payload{live}, time.Minute).Err())
			requireInstanceResult(t, store, sid, uuid.New(), 1, time.Hour, session.InstanceAdmitted)
		})
	}
}

type instanceBoundaryHook struct {
	before func(context.Context, goredis.Cmder) error
}

func (instanceBoundaryHook) DialHook(next goredis.DialHook) goredis.DialHook { return next }
func (instanceBoundaryHook) ProcessPipelineHook(next goredis.ProcessPipelineHook) goredis.ProcessPipelineHook {
	return next
}
func (h instanceBoundaryHook) ProcessHook(next goredis.ProcessHook) goredis.ProcessHook {
	return func(ctx context.Context, cmd goredis.Cmder) error {
		if err := h.before(ctx, cmd); err != nil {
			return err
		}
		return next(ctx, cmd)
	}
}

func TestInstanceAdmissionRereadsChangesAtTheAtomicBoundary(t *testing.T) {
	for _, action := range []string{"destroy", "expire", "corrupt", "update", "never settles"} {
		t.Run(action, func(t *testing.T) {
			store, client, raw, sid := instanceFixture(t)
			_, err := store.Get(t.Context(), sid)
			require.NoError(t, err, "the caller resolved the session before admission")
			require.NoError(t, admitInstanceScript.Load(t.Context(), client).Err())
			var attempts atomic.Int32
			client.AddHook(instanceBoundaryHook{before: func(ctx context.Context, cmd goredis.Cmder) error {
				if cmd.Name() != "evalsha" && cmd.Name() != "eval" {
					return nil
				}
				attempt := attempts.Add(1)
				if action != "never settles" && attempt > 1 {
					return nil
				}
				switch action {
				case "destroy":
					return NewStore(raw, time.Minute, time.Minute).Destroy(ctx, sid, "logout")
				case "expire":
					return raw.PExpire(ctx, keyPrefix+sid, 0).Err()
				case "corrupt":
					return raw.Set(ctx, keyPrefix+sid, `[]`, time.Minute).Err()
				default:
					live := testSession(time.Hour)
					live.LastRefreshedAt = int64(attempt)
					return NewStore(raw, time.Minute, time.Minute).Update(ctx, sid, live)
				}
			}})
			state, err := store.AdmitInstance(t.Context(), sid, uuid.New(), 1, time.Hour)
			switch action {
			case "destroy":
				var terminated *session.TerminatedError
				require.ErrorAs(t, err, &terminated)
			case "expire":
				require.ErrorIs(t, err, domain.ErrNotFound)
			case "corrupt":
				require.ErrorContains(t, err, "session decode")
			case "update":
				require.NoError(t, err)
				require.Equal(t, session.InstanceAdmitted, state)
				require.EqualValues(t, 2, attempts.Load())
			default:
				require.ErrorIs(t, err, errUpdateContended)
				require.EqualValues(t, updateAttempts, attempts.Load())
			}
			if action != "update" {
				require.Zero(t, state)
				require.Zero(t, raw.Exists(t.Context(), instancesKey(sid)).Val())
			}
		})
	}
}

func TestInstanceAdmissionOutagesNeverBecomeLimitOrMissingSession(t *testing.T) {
	for _, boundary := range []string{"read", "script"} {
		t.Run(boundary, func(t *testing.T) {
			store, client, raw, sid := instanceFixture(t)
			if boundary == "read" {
				require.NoError(t, client.Close())
			} else {
				require.NoError(t, admitInstanceScript.Load(t.Context(), client).Err())
				client.AddHook(instanceBoundaryHook{before: func(_ context.Context, cmd goredis.Cmder) error {
					if cmd.Name() == "evalsha" || cmd.Name() == "eval" {
						return client.Close()
					}
					return nil
				}})
			}
			state, err := store.AdmitInstance(t.Context(), sid, uuid.New(), 1, time.Hour)
			require.Error(t, err)
			require.Zero(t, state)
			require.NotErrorIs(t, err, domain.ErrNotFound)
			var terminated *session.TerminatedError
			require.False(t, errors.As(err, &terminated))
			require.Zero(t, raw.Exists(t.Context(), instancesKey(sid)).Val())
		})
	}
}

func TestDestroyKeepsTombstoneWhenInstancesDeletionFails(t *testing.T) {
	store, client, raw, sid := instanceFixture(t)
	requireInstanceResult(t, store, sid, uuid.New(), 1, time.Hour, session.InstanceAdmitted)
	client.AddHook(instanceBoundaryHook{before: func(ctx context.Context, cmd goredis.Cmder) error {
		if cmd.Name() != "del" {
			return nil
		}
		_, err := NewStore(raw, time.Minute, time.Minute).Get(ctx, sid)
		var terminated *session.TerminatedError
		require.ErrorAs(t, err, &terminated, "tombstone must precede the deletion command")
		require.EqualValues(t, 1, raw.HLen(ctx, instancesKey(sid)).Val())
		return client.Close()
	}})
	require.ErrorContains(t, store.Destroy(t.Context(), sid, "logout"), "session destroy instances")
	_, err := NewStore(raw, time.Minute, time.Minute).Get(t.Context(), sid)
	var terminated *session.TerminatedError
	require.ErrorAs(t, err, &terminated)
	require.EqualValues(t, 1, raw.HLen(t.Context(), instancesKey(sid)).Val())
	require.NoError(t, NewStore(raw, time.Minute, time.Minute).Destroy(t.Context(), sid, "logout"))
	require.Zero(t, raw.Exists(t.Context(), instancesKey(sid)).Val())
}

func TestInstanceAdmissionRequiresLiveSessionTTL(t *testing.T) {
	store, _, raw, sid := instanceFixture(t)
	require.NoError(t, raw.Persist(t.Context(), keyPrefix+sid).Err())
	state, err := store.AdmitInstance(t.Context(), sid, uuid.New(), 1, time.Hour)
	require.ErrorContains(t, err, "positive session TTL")
	require.Zero(t, state)
	require.Zero(t, raw.Exists(t.Context(), instancesKey(sid)).Val())
}
