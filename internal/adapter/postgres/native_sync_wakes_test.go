package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// A committed-stream NOTIFY wakes every current sync waiter; the listener announces itself once LISTEN holds.
func TestNativeStreamWakesFanOutNotifications(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wakes := NewNativeStreamWakes(pgscope.New(pool), zap.NewNop())
	a, cancelA := wakes.Subscribe()
	defer cancelA()
	b, cancelB := wakes.Subscribe()
	go wakes.Run(ctx)

	awaitWake(t, a, "connect broadcast")
	awaitWake(t, b, "connect broadcast")
	cancelB()
	_, err := pool.Exec(ctx, "SELECT pg_notify('native_stream', '42')")
	require.NoError(t, err)
	awaitWake(t, a, "notification")
	select {
	case <-b:
		t.Fatal("a cancelled waiter must not be woken")
	case <-time.After(100 * time.Millisecond):
	}

	_, err = pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
 WHERE datname = current_database() AND query = 'LISTEN "native_stream"'`)
	require.NoError(t, err)
	awaitWake(t, a, "re-established after the listen connection dropped")
}

func awaitWake(t *testing.T, wake <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-wake:
	case <-time.After(5 * time.Second):
		t.Fatalf("no wake: %s", what)
	}
}

// An unreachable database fails every sync read, and the LISTEN loop keeps retrying until shutdown instead
// of exiting or spinning.
func TestNativeSyncReadsAndWakesUnderDatabaseOutage(t *testing.T) {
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
