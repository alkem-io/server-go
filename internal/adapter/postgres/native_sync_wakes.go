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
	subs   map[chan struct{}]struct{}
	byID   map[uuid.UUID]map[chan struct{}]struct{}
}

func NewNativeStreamWakes(source *pgscope.Source, logger *zap.Logger) *NativeStreamWakes {
	return &NativeStreamWakes{source: source, logger: logger, subs: map[chan struct{}]struct{}{},
		byID: map[uuid.UUID]map[chan struct{}]struct{}{}}
}

func (w *NativeStreamWakes) SubscribeActor(actor uuid.UUID) (<-chan struct{}, func([]app.ConversationSyncRoom), func()) {
	ch := make(chan struct{}, 1)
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
				w.byID[id] = map[chan struct{}]struct{}{}
			}
			w.byID[id][ch] = struct{}{}
		}
		if len(next) == 0 {
			delete(w.subs, ch)
		} else {
			w.subs[ch] = struct{}{}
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

func (w *NativeStreamWakes) broadcast(payload string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if payload == "" {
		wakeStreams(w.subs)
		return
	}
	if id, err := uuid.Parse(payload); err == nil && id != uuid.Nil {
		wakeStreams(w.byID[id])
		wakeStreams(w.byID[uuid.Nil])
	}
}

func wakeStreams(subs map[chan struct{}]struct{}) {
	for ch := range subs {
		select {
		case ch <- struct{}{}:
		default: // a pending hint already covers this one
		}
	}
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
