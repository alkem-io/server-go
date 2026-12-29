package postgres

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// syncSlotTracer holds every sync read at its snapshot, inside its read transaction, until the test releases it.
type syncSlotTracer struct{ entered, release chan struct{} }

func (s syncSlotTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: NativeSyncConversationSnapshot ") {
		s.entered <- struct{}{}
		<-s.release
	}
	return ctx
}

func (syncSlotTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A burst of sync reads larger than the sync slots (MATRIX_SYNC_DB_SLOTS, user 2026-12-29) holds no more connections
// than there are slots, and other queries still get a connection while it lasts. A read waiting for a slot holds no
// connection, gives up only when its own request ends, and is served once a slot frees: nothing is refused.
func TestSyncReadsHoldNoMoreConnectionsThanTheirSlots(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := testkit.RegistryDatabase(t)
	viewer, _, _ := creationTestActors(t, base)
	tracer := syncSlotTracer{entered: make(chan struct{}, 8), release: make(chan struct{})}
	cfg := base.Config().Copy()
	cfg.MaxConns, cfg.MinConns = 4, 0
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	var released sync.Once
	release := func() { released.Do(func() { close(tracer.release) }) }
	t.Cleanup(release) // runs before pool.Close, which waits for the held reads
	const slots, burst = 2, 6
	store := registeredStore(t, pgscope.New(pool)).WithSyncSlots(slots)
	read := func(ctx context.Context) error {
		_, err := store.ReadConversationSync(conversationCreateActor(ctx, viewer), app.ConversationSyncRead{ConversationRooms: []uuid.UUID{}})
		return err
	}
	done := make(chan error, burst)
	for range burst {
		go func() { done <- read(ctx) }()
	}
	for range slots {
		select {
		case <-tracer.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("a sync read did not take a slot")
		}
	}
	require.Never(t, func() bool { return len(tracer.entered) > 0 }, 200*time.Millisecond, 10*time.Millisecond,
		"no read beyond the slots enters its transaction")
	require.EqualValues(t, slots, pool.Stat().AcquiredConns(), "the burst holds one connection per slot")
	quick, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var one int
	require.NoError(t, pool.QueryRow(quick, "SELECT 1").Scan(&one), "another query gets a connection during the burst")

	leaving, leave := context.WithCancel(ctx)
	left := make(chan error, 1)
	go func() { left <- read(leaving) }()
	leave()
	require.ErrorIs(t, <-left, context.Canceled, "a waiting read gives up when its request ends")

	release()
	for range burst {
		require.NoError(t, <-done, "every read of the burst is served")
	}
}
