package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/antst/go-yjs/backend"
	"github.com/antst/go-yjs/backend/persistence"

	persistinprocess "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/persistence/inprocess"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
)

// wedgeRoom builds a room with NO run loop and registers it so the manager's first
// acquire returns it. Because nothing drains its command channel, a command
// enqueued into it is never processed — modelling the join/purge-vs-teardown race
// where enqueue's buffered send wins against a concurrently-closing room. Tearing
// the room down (finish) then closes its done channel and removes it from the
// registry, exactly as a real cmdClose / idle release would.
func wedgeRoom(t *testing.T, m *Manager, deps testDeps, id model.DocumentID) *Room {
	t.Helper()
	room, err := newRoom(context.Background(), id, model.ContentTypeMemo, deps.Deps, m.cfg, NopMetrics{}, zap.NewNop())
	if err != nil {
		t.Fatalf("newRoom: %v", err)
	}
	room.onReleased = func() { m.remove(id, room) }
	m.mu.Lock()
	m.rooms[id] = room
	m.mu.Unlock()
	return room
}

// TestJoinDoesNotHangWhenRoomTearsDownAfterEnqueue is the regression guard for the
// join-vs-teardown race. Manager.Join's enqueue can win the buffered-send race into
// a room whose run loop then exits without processing the join, so the join result
// is never written. A bare `<-res` would block the join goroutine — and leak the
// hijacked WebSocket behind it — forever; the fix selects on the room's done
// channel and retries against a fresh room.
func TestJoinDoesNotHangWhenRoomTearsDownAfterEnqueue(t *testing.T) {
	m, deps := testManager(t, RoomConfig{SendBuffer: 16, SaveDebounce: time.Hour, IdleTimeout: time.Hour, BackendTimeout: 5 * time.Second})
	id := model.DocumentID("doc-join-teardown-race")
	room := wedgeRoom(t, m, deps, id)

	c := newFakeClient(t)
	joinErr := make(chan error, 1)
	// Join now requires the document to exist; register it so the test exercises
	// the behaviour it is actually about.
	if err := m.PreRegister(context.Background(), model.Metadata{ID: id, ContentType: model.ContentTypeMemo}); err != nil {
		t.Fatalf("pre-register: %v", err)
	}
	go func() {
		_, _, err := m.Join(context.Background(), JoinRequest{ID: id, Content: model.ContentTypeMemo, Identity: c.identity, Conn: c})
		joinErr <- err
	}()

	// Wait until Join has enqueued cmdJoin into the wedged (un-drained) room: at that
	// point Join is committed to waiting for either the result or the teardown.
	waitFor(t, "cmdJoin buffered in the wedged room", func() bool { return len(room.commands) == 1 })

	// Tear the room down with its cmdJoin still unprocessed (mirrors a concurrent
	// cmdClose / idle release): closes room.done and drops it from the registry.
	// Without the fix, Join is parked on <-res forever.
	room.teardown(model.NewSessionEnd(model.CodeServerShutdown), nil)

	select {
	case err := <-joinErr:
		if err != nil {
			t.Fatalf("Join should retry into a fresh room and succeed, got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Join hung after the room tore down with its cmdJoin still unprocessed")
	}
}

// TestJoinSurvivesThreeConsecutiveTeardowns: a join has no retry count. Each
// acquired room tears down with the join still queued, three times in a row, and
// the join is admitted by the fourth room.
func TestJoinSurvivesThreeConsecutiveTeardowns(t *testing.T) {
	m, deps := testManager(t, RoomConfig{SendBuffer: 16, SaveDebounce: time.Hour, IdleTimeout: time.Hour, BackendTimeout: 5 * time.Second})
	id := model.DocumentID("doc-join-three-teardowns")
	room := wedgeRoom(t, m, deps, id)
	if err := m.PreRegister(context.Background(), model.Metadata{ID: id, ContentType: model.ContentTypeMemo}); err != nil {
		t.Fatalf("pre-register: %v", err)
	}
	c := newFakeClient(t)
	joinErr := make(chan error, 1)
	go func() {
		_, _, err := m.Join(context.Background(), JoinRequest{ID: id, Content: model.ContentTypeMemo, Identity: c.identity, Conn: c})
		joinErr <- err
	}()

	for i := range 3 {
		waitFor(t, "cmdJoin buffered in the wedged room", func() bool { return len(room.commands) == 1 })
		dead := room
		// The next wedged room is registered before this one tears down, so the
		// join's retry acquires it; the last teardown leaves the registry empty.
		if i < 2 {
			room = wedgeRoom(t, m, deps, id)
		}
		dead.teardown(model.NewSessionEnd(model.CodeServerShutdown), nil)
	}

	select {
	case err := <-joinErr:
		if err != nil {
			t.Fatalf("Join after three teardowns = %v, want admitted", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Join did not finish after the third teardown")
	}
}

// TestCloseDeletedDoesNotHangWhenRoomTearsDownAfterEnqueue is the same race on
// the lifecycle path: cmdCloseDeleted can land in a room that tears down without
// running it, so the result channel is never written. CloseDeleted selects on
// room.done and treats the already-evicted room as success instead of blocking.
func TestCloseDeletedDoesNotHangWhenRoomTearsDownAfterEnqueue(t *testing.T) {
	m, deps := testManager(t, RoomConfig{SendBuffer: 16, SaveDebounce: time.Hour, IdleTimeout: time.Hour, BackendTimeout: 5 * time.Second})
	id := model.DocumentID("doc-purge-teardown-race")
	room := wedgeRoom(t, m, deps, id)

	purgeErr := make(chan error, 1)
	go func() { purgeErr <- m.CloseDeleted(context.Background(), id) }()

	waitFor(t, "cmdCloseDeleted buffered in the wedged room", func() bool { return len(room.commands) == 1 })
	room.teardown(model.NewSessionEnd(model.CodeServerShutdown), nil)

	select {
	case err := <-purgeErr:
		if err != nil {
			t.Fatalf("CloseDeleted should accept an already-evicted room, got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("CloseDeleted hung after the room tore down with its command unprocessed")
	}
}

// CloseDeleted must settle truthfully for every boundary around its one room
// command: refusal before enqueue, caller cancellation after enqueue, a room
// result, and the room's own bounded-queue deadline. These are broker delivery
// outcomes, so hanging or converting one into success would either block the
// lifecycle consumer or acknowledge a deletion whose live room remains open.
func TestCloseDeletedCommandBoundaries(t *testing.T) {
	newWedge := func(t *testing.T, id model.DocumentID) (*Manager, *Room) {
		t.Helper()
		m, deps := testManager(t, RoomConfig{
			SendBuffer: 16, SaveDebounce: time.Hour, IdleTimeout: time.Hour, BackendTimeout: 5 * time.Second,
		})
		return m, wedgeRoom(t, m, deps, id)
	}
	fillCommands := func(room *Room) {
		for i := 0; i < cap(room.commands); i++ {
			room.commands <- command{kind: cmdMessage}
		}
	}

	t.Run("inactive room is already closed", func(t *testing.T) {
		m, room := newWedge(t, "inactive-close")
		room.lc.state.Store(int32(stateDraining))
		if err := m.CloseDeleted(context.Background(), room.id); err != nil {
			t.Fatalf("CloseDeleted = %v, want success for an already-closing room", err)
		}
	})

	t.Run("caller cancellation while enqueue is blocked is returned", func(t *testing.T) {
		m, room := newWedge(t, "blocked-canceled-close")
		fillCommands(room)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := m.CloseDeleted(ctx, room.id); !errors.Is(err, context.Canceled) {
			t.Fatalf("CloseDeleted = %v, want context.Canceled", err)
		}
	})

	t.Run("caller cancellation is returned", func(t *testing.T) {
		m, room := newWedge(t, "accepted-canceled-close")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := m.CloseDeleted(ctx, room.id); !errors.Is(err, context.Canceled) {
			t.Fatalf("CloseDeleted = %v, want context.Canceled", err)
		}
	})

	t.Run("room result is propagated", func(t *testing.T) {
		m, room := newWedge(t, "room-result-close")
		want := errors.New("room close failed")
		result := make(chan error, 1)
		go func() { result <- m.CloseDeleted(context.Background(), room.id) }()
		waitFor(t, "close command enqueue", func() bool { return len(room.commands) == 1 })
		cmd := <-room.commands
		cmd.done2 <- want
		if err := <-result; !errors.Is(err, want) {
			t.Fatalf("CloseDeleted = %v, want %v", err, want)
		}
	})

	t.Run("a full room waits until the delivery ends", func(t *testing.T) {
		m, room := newWedge(t, "enqueue-deadline-close")
		fillCommands(room)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		if err := m.CloseDeleted(ctx, room.id); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("CloseDeleted = %v, want the delivery's own deadline", err)
		}
	})
}

// gateStore wraps a CheckpointStore and holds SaveCheckpoint open until release
// is closed, so a test can observe whether Manager.Close returns before the final
// shutdown save has actually been written.
type gateStore struct {
	inner   *persistinprocess.Store
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (g *gateStore) SaveCheckpoint(ctx context.Context, req persistence.SaveCheckpointRequest) (persistence.Revision, error) {
	g.once.Do(func() { close(g.started) })
	select {
	case <-g.release:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	return g.inner.SaveCheckpoint(ctx, req)
}

func (g *gateStore) LoadCheckpoint(ctx context.Context, id backend.DocumentID) (persistence.Checkpoint, error) {
	return g.inner.LoadCheckpoint(ctx, id)
}

func (g *gateStore) FenceMode() persistence.FenceMode { return g.inner.FenceMode() }

// TestManagerCloseWaitsForFinalSnapshotDrain is the regression guard for the
// shutdown snapshot-loss bug: Manager.Close enqueued cmdClose and returned
// immediately, so App.Close went on to tear down the metadata/blob backends while
// the rooms were still asynchronously persisting their final snapshot — losing the
// last debounce window of edits. The fix makes Close block until every room has
// finished its final persist (r.done). Here we hold the blob Put open and assert
// Close stays blocked until we release it, then that the snapshot landed durably.
func TestManagerCloseWaitsForFinalSnapshotDrain(t *testing.T) {
	deps := newTestDeps()
	gate := &gateStore{inner: deps.store, started: make(chan struct{}), release: make(chan struct{})}
	deps.Checkpoint = gate
	// SaveDebounce/IdleTimeout long so the ONLY persist is the cmdClose one and the
	// room does not release on its own mid-test.
	m := NewManager(context.Background(), deps.Deps, RoomConfig{SendBuffer: 16, SaveDebounce: time.Hour, IdleTimeout: time.Hour, BackendTimeout: 30 * time.Second}, nil, zap.NewNop())

	id := model.DocumentID("doc-shutdown-drain")
	c := newFakeClient(t)
	c.join(m, id, model.ContentTypeMemo)
	c.observeUpdates()
	// A real edit dirties the room, so cmdClose has a snapshot to persist (a clean
	// room's persist is a no-op and would never reach the blob).
	c.withDoc(func(doc *ycrdt.Doc) { insertText(doc, "shutdown-edit") })

	closeReturned := make(chan struct{})
	go func() { m.Close(); close(closeReturned) }()

	// The final snapshot persist must start — proving Close enqueued cmdClose and the
	// room is mid-persist...
	select {
	case <-gate.started:
	case <-time.After(3 * time.Second):
		t.Fatal("final snapshot persist never started after Close (room not dirtied or cmdClose never ran)")
	}
	// ...and Close must NOT have returned while that persist is still in flight.
	// Without the fix Close returns here, and App.Close would then close the durable
	// backends out from under the in-flight Put.
	select {
	case <-closeReturned:
		t.Fatal("Manager.Close returned before the final snapshot completed (backends could close mid-save → lost edits)")
	case <-time.After(150 * time.Millisecond):
	}

	close(gate.release) // let the persist finish
	select {
	case <-closeReturned:
	case <-time.After(3 * time.Second):
		t.Fatal("Manager.Close did not return after the final snapshot completed")
	}

	// The final snapshot actually landed durably.
	if _, err := deps.meta.Load(context.Background(), id); err != nil {
		t.Fatalf("metadata index not saved after shutdown drain: %v", err)
	}
}

// TestARoomLeavesTheRegistryBeforeItsDoneChannelCloses pins the release order. A
// caller woken by done acquires again at once; if the room were still registered
// then, it would be handed the same dead room.
func TestARoomLeavesTheRegistryBeforeItsDoneChannelCloses(t *testing.T) {
	m, deps := testManager(t, RoomConfig{SendBuffer: 16, SaveDebounce: time.Hour, IdleTimeout: time.Hour})
	room := wedgeRoom(t, m, deps, "doc-release-order")
	remove, released := room.onReleased, false
	room.onReleased = func() {
		released = true
		select {
		case <-room.done:
			t.Error("done closed while the room was still registered")
		default:
		}
		remove()
	}

	releaseRoom(room)()

	if !released || m.RoomCount() != 0 {
		t.Fatalf("released = %v with %d rooms registered, want the room gone", released, m.RoomCount())
	}
	<-room.done
}

// drainingWhiteboard idles a real room out and holds its teardown inside the
// final contribution emit: the room refuses commands but is still registered,
// until release is called. It must run in a synctest bubble, whose clock reaches
// the idle timeout by itself. The board it saved holds one element, "saved".
func drainingWhiteboard(t *testing.T) (m *Manager, id uuid.UUID, release func()) {
	t.Helper()
	deps := newTestDeps()
	emit := newBlockingContributor()
	deps.Contributor = emit
	// The window is longer than the idle timeout, so the only emit is teardown's.
	m = NewManager(context.Background(), deps.Deps, RoomConfig{
		SendBuffer: 16, SaveDebounce: time.Hour, IdleTimeout: time.Minute, ContributionWindow: time.Hour,
	}, nil, zap.NewNop())
	release = sync.OnceFunc(func() { close(emit.release) })
	t.Cleanup(func() { release(); m.Close() })

	id = uuid.New()
	c := newFakeClientWithIdentity(t, uuid.NewString())
	c.join(m, model.DocumentID(id.String()), model.ContentTypeWhiteboard)
	c.observeUpdates()
	c.addElement("saved", map[string]any{"index": "a0", "type": "rectangle"})
	c.session.Leave()
	<-emit.started
	if m.RoomCount() != 1 {
		t.Fatalf("precondition: %d rooms, want the draining room still registered", m.RoomCount())
	}
	return m, id, release
}

// TestJoinWaitsForADrainingRoom covers a join that arrives after teardown began
// but before the room left the registry. It must wait for the room to finish, and
// each way that wait can end has its own answer.
func TestJoinWaitsForADrainingRoom(t *testing.T) {
	for _, tc := range []struct {
		name string
		// end acts while the join waits; the room is still held in teardown.
		end func(m *Manager, id model.DocumentID, cancelJoin func())
		// answersFirst is set when the join must return without the room finishing.
		answersFirst bool
		want         error
	}{
		{name: "the room finishes", want: nil},
		{
			name:         "the caller gives up",
			end:          func(_ *Manager, _ model.DocumentID, cancelJoin func()) { cancelJoin() },
			answersFirst: true,
			want:         context.Canceled,
		},
		{
			name: "the manager shuts down",
			end:  func(m *Manager, _ model.DocumentID, _ func()) { go m.Close() },
			want: ErrShuttingDown,
		},
		{
			name: "the owner deletes the document",
			end: func(m *Manager, id model.DocumentID, _ func()) {
				if err := m.CloseDeleted(context.Background(), id); err != nil {
					t.Errorf("CloseDeleted: %v", err)
				}
			},
			want: errRoomUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, board, release := drainingWhiteboard(t)
				id := model.DocumentID(board.String())
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				joined := make(chan error, 1)
				c := newFakeClient(t)
				go func() {
					_, _, err := m.Join(ctx, JoinRequest{ID: id, Content: model.ContentTypeWhiteboard, Identity: c.identity, Conn: c})
					joined <- err
				}()

				synctest.Wait()
				if len(joined) != 0 {
					t.Fatalf("Join returned %v while the room was still draining, want it to wait", <-joined)
				}
				if tc.end != nil {
					tc.end(m, id, cancel)
					synctest.Wait()
				}
				if answered := len(joined) == 1; answered != tc.answersFirst {
					t.Fatalf("Join answered before the room finished = %v, want %v", answered, tc.answersFirst)
				}
				release()
				if err := <-joined; !errors.Is(err, tc.want) {
					t.Fatalf("Join = %v, want %v", err, tc.want)
				}
			})
		})
	}
}

// TestWhiteboardReadWaitsForADrainingRoom is the same window for the requests that
// open a board without a socket: they share acquire, and used to answer "busy".
func TestWhiteboardReadWaitsForADrainingRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, id, release := drainingWhiteboard(t)
		type answer struct {
			scene   WhiteboardScene
			outcome string
		}
		read := make(chan answer, 1)
		go func() {
			scene, outcome := m.ReadWhiteboardScene(context.Background(), id)
			read <- answer{scene, outcome}
		}()

		synctest.Wait()
		if len(read) != 0 {
			t.Fatalf("the read answered %q while the room was still draining, want it to wait", (<-read).outcome)
		}
		release()
		if got := <-read; got.outcome != "" || len(got.scene.Elements) != 1 {
			t.Fatalf("read = outcome %q with %d elements, want the one saved element", got.outcome, len(got.scene.Elements))
		}
	})
}
