package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// slotGate counts the connections sync requests hold, from their admission on, and, while closed, holds each sync read
// at its snapshot inside its read transaction.
type slotGate struct {
	matrixWakeTracer
	closed        atomic.Pointer[chan struct{}]
	reading       atomic.Int32
	conns         sync.Map
	held, maxHeld atomic.Int32
}

func (g *slotGate) TraceQueryStart(ctx context.Context, c *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = g.matrixWakeTracer.TraceQueryStart(ctx, c, data)
	if gate := g.closed.Load(); gate != nil && strings.HasPrefix(data.SQL, "-- name: NativeSyncConversationSnapshot ") {
		g.reading.Add(1)
		defer g.reading.Add(-1)
		select {
		case <-*gate:
		case <-ctx.Done(): // a failed test's cleanup cancels the held syncs
		}
	}
	return ctx
}

func (*slotGate) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return ctx
}

func (g *slotGate) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, data pgxpool.TraceAcquireEndData) {
	if data.Err != nil || ctx.Value(matrixWakePollKey{}) == nil {
		return
	}
	g.conns.Store(data.Conn, struct{}{})
	for held := g.held.Add(1); ; {
		most := g.maxHeld.Load()
		if held <= most || g.maxHeld.CompareAndSwap(most, held) {
			return
		}
	}
}

func (g *slotGate) TraceRelease(_ *pgxpool.Pool, data pgxpool.TraceReleaseData) {
	if _, ok := g.conns.LoadAndDelete(data.Conn); ok {
		g.held.Add(-1)
	}
}

// Requests reading the conversation snapshot hold at most MATRIX_SYNC_DB_SLOTS database connections, one each, from
// their admission to their answer (user, 2026-12-29: "even on busy system we have one connection available for
// everything else"). A sync gives its slot back while it waits for news, so more syncs wait than there are slots. A
// woken burst wider than the slots reads a slot's worth at a time, a new sync's admission waits for a slot, and other
// queries still get the connection left. A request waiting for a slot gives up only when it ends, and every woken sync
// is served.
func TestMatrixSyncRequestsHoldNoMoreConnectionsThanTheirSlots(t *testing.T) {
	f := newProducerFixture(t)
	ctx := t.Context()
	const slots, syncs = 8, 11 // the stack's MATRIX_SYNC_DB_SLOTS, and a burst three wider
	writer, wSubject := convOtherActor(t, f.pool, "slot-writer", "Slot Writer")
	principals := matrixMediaStackPrincipals{"uploader": {Subject: wSubject, RequesterID: writer, EffectiveID: writer, DeviceID: "SLOT-WRITER"}}
	tokens := make([]string, syncs)
	for i := range tokens {
		tokens[i] = "slot-" + strconv.Itoa(i)
		actor, subject := convOtherActor(t, f.pool, tokens[i], "Slot "+strconv.Itoa(i))
		principals[tokens[i]] = app.MatrixPrincipal{Subject: subject, RequesterID: actor, EffectiveID: actor, DeviceID: strings.ToUpper(tokens[i])}
	}
	room := convRoom(t, f.pool, writer, principals[tokens[0]].EffectiveID, false)
	for _, token := range tokens[1:] {
		_, err := f.pool.Exec(ctx, "INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')", principals[token].EffectiveID, room)
		require.NoError(t, err)
	}
	gate := &slotGate{}
	cfg := f.pool.Config().Copy()
	cfg.MaxConns, cfg.MinConns = slots+1, 0 // the default: one slot fewer than connections
	cfg.ConnConfig.Tracer = gate
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	closed := make(chan struct{})
	var opened sync.Once
	open := func() { opened.Do(func() { gate.closed.Store(nil); close(closed) }) }
	t.Cleanup(open) // runs before pool.Close, which waits for the held reads
	stack := newMatrixMediaStack(t, pool, principals)
	require.Eventually(t, func() bool {
		var n int
		err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND query='LISTEN "native_stream"'`).Scan(&n)
		return err == nil && n == 1
	}, 5*time.Second, 10*time.Millisecond)

	polls := make([]*matrixWakePoll, syncs)
	for i, token := range tokens {
		polls[i] = startMatrixWakePoll(t, stack, token) // reads its first snapshot only because the waiting syncs gave their slots back
	}
	gate.closed.Store(&closed)
	stack.send(t, room, "slot-burst", []byte(`{"msgtype":"m.text","body":"slots"}`), http.StatusOK)
	require.Eventually(t, func() bool { return gate.reading.Load() == slots }, 5*time.Second, 5*time.Millisecond)

	late, cancelLate := context.WithCancel(context.WithValue(ctx, matrixWakePollKey{}, &matrixWakePoll{first: make(chan struct{}, 1)}))
	defer cancelLate()
	lateDone := make(chan struct{})
	go func() {
		defer close(lateDone)
		request := httptest.NewRequestWithContext(late, http.MethodGet, "/_matrix/client/v3/sync?set_presence=offline", nil)
		request.Header.Set("Authorization", "Bearer "+tokens[0])
		stack.core.ServeHTTP(httptest.NewRecorder(), request)
	}()
	require.Never(t, func() bool { return gate.reading.Load() > slots || gate.held.Load() > slots }, 300*time.Millisecond, 5*time.Millisecond,
		"the woken syncs past the slots and a new sync's admission must wait for a slot, holding no connection")
	require.EqualValues(t, slots, gate.held.Load())
	var one int
	require.NoError(t, pool.QueryRow(ctx, "SELECT 1").Scan(&one), "the connection left to the rest of Core")
	cancelLate()
	select {
	case <-lateDone:
	case <-time.After(5 * time.Second):
		t.Fatal("a request waiting for a slot ends with its request")
	}

	open()
	for i, p := range polls {
		select {
		case <-p.done:
		case <-time.After(10 * time.Second):
			t.Fatalf("woken sync %d was not served", i)
		}
		require.Equal(t, http.StatusOK, p.recorder.Code, "%s", p.recorder.Body)
		var result struct {
			Rooms struct{ Join map[string]json.RawMessage }
		}
		require.NoError(t, json.Unmarshal(p.recorder.Body.Bytes(), &result))
		require.Contains(t, result.Rooms.Join, stack.ids.Room(room))
	}
	require.LessOrEqual(t, gate.maxHeld.Load(), int32(slots), "sync requests held more connections than their slots")
}
