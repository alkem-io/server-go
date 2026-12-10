package scope_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/testkit"
)

// An undeclared channel or a missing callback is refused before any connection is attempted (the
// unreachable server would otherwise answer with a dial error), and a dial error wakes nobody.
func TestListenRefusesBeforeConnecting(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	woke := false
	err = scope.New(pool).Listen(ctx, "elsewhere", func(string) { woke = true })
	require.ErrorIs(t, err, scope.ErrUndeclaredChannel)
	require.ErrorIs(t, scope.New(pool).Listen(ctx, scope.NativeStreamChannel, nil), scope.ErrNilNotify)

	err = scope.New(pool).Listen(ctx, scope.NativeStreamChannel, func(string) { woke = true })
	require.Error(t, err, "a declared channel on an unreachable server returns the dial error")
	assert.NotErrorIs(t, err, scope.ErrUndeclaredChannel)
	assert.False(t, woke, "no wake without an established listen")
}

// failListen fails the LISTEN statement itself, after the connection is up.
type failListen struct{}

func (failListen) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "LISTEN ") {
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return failed
	}
	return ctx
}

func (failListen) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// The establish wake fires only once LISTEN holds; a LISTEN that fails returns its error and
// wakes no one, since a waiter woken before the listen would re-read and then miss the next NOTIFY.
func TestListenWakesNobodyWhenListenFails(t *testing.T) {
	ctx := t.Context()
	cfg := testkit.RegistryDatabase(t).Config().Copy()
	cfg.ConnConfig.Tracer = failListen{}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	woke := false
	err = scope.New(pool).Listen(ctx, scope.NativeStreamChannel, func(string) { woke = true })
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, woke)
}

// One dedicated connection, whose only statement is LISTEN, wakes once when the listen is
// established and once per NOTIFY, holds no pooled connection, and is gone when its context ends.
func TestListenWakesOnEstablishThenOncePerNotify(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	live := t.Context()
	wakes, done, cancel := listenUntilCleanup(t, scope.New(pool))
	awaitListenWake(t, wakes, "establish")
	n, err := listenConnections(live, pool)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "one dedicated connection whose only statement was LISTEN")
	assert.Zero(t, pool.Stat().AcquiredConns(), "no pooled connection is held")

	_, err = pool.Exec(live, `SELECT pg_notify('native_stream', '1')`)
	require.NoError(t, err)
	awaitListenWake(t, wakes, "notify")
	select {
	case <-wakes:
		t.Fatal("one wake per NOTIFY")
	case <-time.After(100 * time.Millisecond):
	}

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.Eventually(t, func() bool {
		n, err := listenConnections(live, pool)
		return err == nil && n == 0
	}, 5*time.Second, 50*time.Millisecond, "the listen connection is closed")
}

// A dropped connection ends Listen with its error, for the caller to reconnect.
func TestListenReturnsTheErrorWhenItsConnectionDrops(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	live := t.Context()
	wakes, done, _ := listenUntilCleanup(t, scope.New(pool))
	awaitListenWake(t, wakes, "establish")
	_, err := pool.Exec(live, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
 WHERE datname = current_database() AND query = 'LISTEN "native_stream"'`)
	require.NoError(t, err)
	select {
	case err := <-done:
		require.Error(t, err)
		assert.NotErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("a dropped connection must end Listen")
	}
}

// listenUntilCleanup runs Listen on the native stream channel. Its cleanup, registered before any assertion, cancels
// it and waits for it to return on every exit path, so no dedicated connection outlives the test's database.
func listenUntilCleanup(t *testing.T, source *scope.Source) (<-chan struct{}, <-chan error, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	wakes := make(chan struct{}, 8)
	done := make(chan error, 1)
	returned := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-returned
	})
	go func(ctx context.Context) {
		defer close(returned)
		done <- source.Listen(ctx, scope.NativeStreamChannel, func(string) {
			select {
			case wakes <- struct{}{}:
			default: // a pending wake already covers this one
			}
		})
	}(ctx)
	return wakes, done, cancel
}

func listenConnections(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	var n int
	err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
 WHERE datname = current_database() AND query = 'LISTEN "native_stream"'`).Scan(&n)
	return n, err
}

func awaitListenWake(t *testing.T, wakes <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-wakes:
	case <-time.After(5 * time.Second):
		t.Fatalf("no wake: %s", what)
	}
}
