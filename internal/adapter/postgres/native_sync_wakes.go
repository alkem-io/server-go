package postgres

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"

	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
)

// NativeStreamWakes indexes each active sync by its actor and current room keys.
type NativeStreamWakes struct {
	source *pgscope.Source
	logger *zap.Logger
	mu     sync.Mutex
	subs   map[chan app.SyncWake]uuid.UUID // each sync with its actor
	byID   map[uuid.UUID]map[chan app.SyncWake]struct{}
}

func NewNativeStreamWakes(source *pgscope.Source, logger *zap.Logger) *NativeStreamWakes {
	return &NativeStreamWakes{source: source, logger: logger, subs: map[chan app.SyncWake]uuid.UUID{},
		byID: map[uuid.UUID]map[chan app.SyncWake]struct{}{}}
}

func (w *NativeStreamWakes) SubscribeActor(actor uuid.UUID) (<-chan app.SyncWake, func([]app.ConversationSyncRoom), func()) {
	ch := make(chan app.SyncWake, 1)
	var keys []uuid.UUID
	set := func(next []uuid.UUID) {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, id := range keys {
			delete(w.byID[id], ch)
			if len(w.byID[id]) == 0 {
				delete(w.byID, id)
			}
		}
		for _, id := range next {
			if w.byID[id] == nil {
				w.byID[id] = map[chan app.SyncWake]struct{}{}
			}
			w.byID[id][ch] = struct{}{}
		}
		if len(next) == 0 {
			delete(w.subs, ch)
		} else {
			w.subs[ch] = actor
		}
		keys = next
	}
	// Until the first projection supplies the rooms, keep concurrent commit hints.
	set([]uuid.UUID{uuid.Nil})
	return ch, func(rooms []app.ConversationSyncRoom) {
		next := make([]uuid.UUID, 1, len(rooms)+1)
		next[0] = actor
		for _, room := range rooms {
			next = append(next, room.ID)
		}
		set(next)
	}, func() { set(nil) }
}

func (w *NativeStreamWakes) broadcast(payload string) { w.wake(payload, app.WakeRooms) }

// WakeTyping wakes the syncs watching the room whose typists changed. Typing is not on the stream, so the waiter
// re-reads the typists only.
func (w *NativeStreamWakes) WakeTyping(room string) { w.wake(room, app.WakeTyping) }

func (w *NativeStreamWakes) wake(payload string, kind app.SyncWake) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if payload == "" {
		for ch := range w.subs {
			signal(ch, app.WakeAccess)
		}
		return
	}
	id, err := uuid.Parse(payload)
	if err != nil || id == uuid.Nil {
		return
	}
	for _, subs := range []map[chan app.SyncWake]struct{}{w.byID[id], w.byID[uuid.Nil]} {
		for ch := range subs {
			if kind > app.WakeTyping && w.subs[ch] == id { // the actor's own key: its grants or a new room
				signal(ch, app.WakeAccess)
			} else {
				signal(ch, kind)
			}
		}
	}
}

// signal leaves the widest pending wake in the one-slot channel. Every sender holds w.mu, so the slot stays free.
func signal(ch chan app.SyncWake, kind app.SyncWake) {
	select {
	case pending := <-ch:
		kind = max(kind, pending)
	default:
	}
	ch <- kind
}

// Run listens until ctx ends, reconnecting after a failure. Every (re)connect broadcasts once, so a waiter that
// slept through an outage re-reads the head.
func (w *NativeStreamWakes) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := w.listen(ctx); err != nil && ctx.Err() == nil {
			w.logger.Warn("native stream listen", zap.Error(err))
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
}

func (w *NativeStreamWakes) listen(ctx context.Context) error {
	return w.source.Listen(ctx, pgscope.NativeStreamChannel, w.broadcast)
}
