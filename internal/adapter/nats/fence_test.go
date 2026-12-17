package nats_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	adapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
)

// This fake destination proves the required harness, not any real adapter's fencing support.
//
//nolint:gocyclo // One concurrent failure scenario exposes the lock-loss ordering.
func TestDestinationFenceAfterLockLossAndPendingPrerequisite(t *testing.T) {
	t.Parallel()
	ctx, pool, broker, js := infrastructure(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	aggregate := uuid.New()
	capability := "fence-" + uuid.NewString()
	eventKind := "test.fence." + uuid.NewString() + ".v1"
	bindTestKinds(t, ctx, pool, store, capability, "reconcile", eventKind)
	oldRequest, releaseOld := make(chan struct{}), make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(releaseOld) })
	var mu sync.Mutex
	fence := 0
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		generation, _ := strconv.Atoi(r.Header.Get("Fence"))
		if generation == 1 {
			close(oldRequest)
			select {
			case <-releaseOld:
			case <-r.Context().Done():
				return
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if generation < fence {
			w.WriteHeader(http.StatusConflict)
			return
		}
		fence = generation
		w.WriteHeader(http.StatusOK)
	}))
	defer destination.Close()
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DELETE FROM outbox WHERE aggregate_id=$1", aggregate)
		require.NoError(t, err)
		require.NoError(t, js.DeleteConsumer(context.Background(), adapter.StreamName, capability))
	})
	require.NoError(t, store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: eventKind, AggregateID: aggregate, Payload: []byte(`{}`)}})
	}))
	send := func(ctx context.Context, generation int) (sendErr error) {
		req, err := http.NewRequestWithContext(ctx, "POST", destination.URL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Fence", strconv.Itoa(generation))
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer func() { sendErr = errors.Join(sendErr, response.Body.Close()) }()
		if response.StatusCode != http.StatusOK {
			return fmt.Errorf("destination rejected stale generation: %d", response.StatusCode)
		}
		return nil
	}
	pid := make(chan uint32, 1)
	oldRejected := make(chan error, 1)
	oldHandler := handlerFunc(func(ctx context.Context, _ app.OutboxMessage) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		defer func() { _ = tx.Rollback(context.Background()) }()
		_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", capability)
		if err != nil {
			return err
		}
		pid <- tx.Conn().PgConn().PID()
		err = send(ctx, 1)
		oldRejected <- err
		return err
	})
	first, err := broker.Consumer(ctx, capability, []kind.Binding{{Kind: eventKind, Capability: capability}}, oldHandler, store, []time.Duration{100 * time.Millisecond})
	require.NoError(t, err)
	firstCtx, firstStop := context.WithCancel(ctx)
	firstDone := make(chan error, 1)
	go func() { firstDone <- first.Run(firstCtx) }()
	defer func() {
		firstStop()
		require.ErrorIs(t, <-firstDone, context.Canceled)
	}()
	publishFixtureEvent(t, ctx, pool, broker, eventKind)
	select {
	case <-oldRequest:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var terminated bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT pg_terminate_backend($1)", <-pid).Scan(&terminated))
	require.True(t, terminated)
	var ready atomic.Bool
	pending := make(chan struct{}, 1)
	applied := make(chan struct{}, 1)
	newHandler := handlerFunc(func(ctx context.Context, _ app.OutboxMessage) error {
		if !ready.Load() {
			select {
			case pending <- struct{}{}:
			default:
			}
			return errors.New("cross-key prerequisite pending")
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		defer func() { _ = tx.Rollback(context.Background()) }()
		_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", capability)
		if err != nil {
			return err
		}
		if err = send(ctx, 2); err != nil {
			return err
		}
		applied <- struct{}{}
		return tx.Commit(ctx)
	})
	second, err := broker.Consumer(ctx, capability, []kind.Binding{{Kind: eventKind, Capability: capability}}, newHandler, store, []time.Duration{100 * time.Millisecond})
	require.NoError(t, err)
	secondCtx, secondStop := context.WithCancel(ctx)
	secondDone := make(chan error, 1)
	go func() { secondDone <- second.Run(secondCtx) }()
	defer func() {
		secondStop()
		require.ErrorIs(t, <-secondDone, context.Canceled)
	}()
	select {
	case <-pending:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	info, err := js.Consumer(ctx, adapter.StreamName, capability)
	require.NoError(t, err)
	state, err := info.Info(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, state.NumAckPending)
	ready.Store(true)
	select {
	case <-applied:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	release.Do(func() { close(releaseOld) })
	select {
	case err = <-oldRejected:
		require.ErrorContains(t, err, "409")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	mu.Lock()
	require.Equal(t, 2, fence)
	mu.Unlock()
}
