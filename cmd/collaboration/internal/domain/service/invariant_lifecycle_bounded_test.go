package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
)

// TestInvLifecycleBounded — INV-LIFECYCLE-BOUNDED. A lifecycle event is bounded
// by its delivery. document.deleted → CloseDeleted enqueues onto the room under
// the delivery's own context; if that room's command buffer is full, the wait
// ends when the delivery's context does, and the error sends the event back for
// redelivery rather than reporting it handled.
func TestInvLifecycleBounded(t *testing.T) {
	m, deps := testManager(t, RoomConfig{SendBuffer: 16, SaveDebounce: time.Hour, IdleTimeout: time.Hour, BackendTimeout: 5 * time.Second})
	id := model.DocumentID("doc-lifecycle-bounded")
	room := wedgeRoom(t, m, deps, id) // registered, no run loop → its command buffer is never drained

	for i := 0; i < cap(room.commands); i++ {
		room.commands <- command{kind: cmdMessage}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.CloseDeleted(ctx, id) }()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("CloseDeleted on a wedged room = %v, want the delivery's own deadline so the event is redelivered", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CloseDeleted did not end with its delivery's context")
	}
}

// TestForwardWaitsForASlotUntilTheConnectionEnds — C07. A frame that meets a
// full command buffer waits for a slot with no private deadline: a buffer that
// drains later still admits it, unannounced. When the connection's context ends
// first, Forward returns.
func TestForwardWaitsForASlotUntilTheConnectionEnds(t *testing.T) {
	t.Run("a draining buffer admits the frame", func(t *testing.T) {
		room := newBareRoom(t)
		room.lc.state.Store(int32(stateActive))
		room.commands = make(chan command, 1)
		room.commands <- command{kind: cmdLeave} // full until the drain below
		conn := &recordingConn{}
		session := &Session{room: room, id: 1, conn: conn}

		go func() {
			time.Sleep(300 * time.Millisecond)
			<-room.commands
		}()
		session.Forward(context.Background(), []byte("waits for the backlog"))

		if got := <-room.commands; string(got.data) != "waits for the backlog" {
			t.Fatalf("admitted command carries %q", got.data)
		}
		if session.dropped.Load() || conn.end() != nil {
			t.Fatal("a frame admitted after a backlog was refused")
		}
	})

	t.Run("a cancelled connection stops waiting", func(t *testing.T) {
		room := newBareRoom(t)
		room.lc.state.Store(int32(stateActive))
		room.commands = make(chan command, 1)
		room.commands <- command{kind: cmdLeave} // full, no consumer
		session := &Session{room: room, id: 1, conn: &recordingConn{}}

		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(100*time.Millisecond, cancel)
		returned := make(chan struct{})
		go func() {
			session.Forward(ctx, []byte("never admitted"))
			close(returned)
		}()
		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			t.Fatal("Forward kept waiting after its connection ended")
		}
		if !session.dropped.Load() {
			t.Fatal("the refused frame did not poison the session")
		}
	})

	t.Run("a closing room announces nothing", func(t *testing.T) {
		room := newBareRoom(t) // never Active: a lifecycle refusal
		conn := &recordingConn{}
		session := &Session{room: room, id: 1, conn: conn}
		session.Forward(context.Background(), []byte("refused by the lifecycle"))
		if conn.end() != nil {
			t.Fatal("a lifecycle refusal sent its own session end; teardown owns the ending")
		}
	})
}
