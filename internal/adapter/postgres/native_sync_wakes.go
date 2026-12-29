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
	subs   map[chan bool]struct{}
	byID   map[uuid.UUID]map[chan bool]struct{}
	hints  map[chan bool]*streamHints // the keys of the stream hints since the waiter last took them
}

type streamHints struct {
	ids map[uuid.UUID]bool
	all bool
}

func NewNativeStreamWakes(source *pgscope.Source, logger *zap.Logger) *NativeStreamWakes {
	return &NativeStreamWakes{source: source, logger: logger, subs: map[chan bool]struct{}{},
		byID: map[uuid.UUID]map[chan bool]struct{}{}, hints: map[chan bool]*streamHints{}}
}

func (w *NativeStreamWakes) SubscribeActor(actor uuid.UUID) (<-chan bool, func([]app.ConversationSyncRoom),
	func() (map[uuid.UUID]bool, bool), func()) {
	ch := make(chan bool, 1)
	hints := &streamHints{}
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
				w.byID[id] = map[chan bool]struct{}{}
			}
			w.byID[id][ch] = struct{}{}
		}
		if len(next) == 0 {
			delete(w.subs, ch)
			delete(w.hints, ch)
		} else {
			w.subs[ch] = struct{}{}
			w.hints[ch] = hints
		}
		keys = next
	}
	watch := func(rooms []app.ConversationSyncRoom) {
		next := make([]uuid.UUID, 1, len(rooms)+1)
		next[0] = actor
		for _, room := range rooms {
			next = append(next, room.ID)
		}
		set(next)
	}
	hinted := func() (map[uuid.UUID]bool, bool) {
		w.mu.Lock()
		defer w.mu.Unlock()
		ids, all := hints.ids, hints.all
		hints.ids, hints.all = nil, false
		return ids, all
	}
	// Until the first projection supplies the rooms, keep concurrent commit hints.
	set([]uuid.UUID{uuid.Nil})
	return ch, watch, hinted, func() { set(nil) }
}

func (w *NativeStreamWakes) broadcast(payload string) {
	if payload == "" {
		w.mu.Lock()
		defer w.mu.Unlock()
		for ch := range w.subs {
			w.hints[ch].all = true
		}
		wakeStreams(w.subs, true)
		return
	}
	if id, err := uuid.Parse(payload); err == nil && id != uuid.Nil {
		w.wake(id, true)
	}
}

// WakeTyping wakes the syncs watching the room whose typists changed. Typing is not on the stream, so the wake
// carries false and the waiter re-reads the typists only.
func (w *NativeStreamWakes) WakeTyping(room uuid.UUID) { w.wake(room, false) }

func (w *NativeStreamWakes) wake(id uuid.UUID, stream bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if stream {
		for ch := range w.byID[id] {
			hints := w.hints[ch]
			if hints.ids == nil {
				hints.ids = map[uuid.UUID]bool{}
			}
			hints.ids[id] = true
		}
		for ch := range w.byID[uuid.Nil] {
			w.hints[ch].all = true // its rooms are not known yet
		}
	}
	wakeStreams(w.byID[id], stream)
	wakeStreams(w.byID[uuid.Nil], stream)
}

func wakeStreams(subs map[chan bool]struct{}, stream bool) {
	for ch := range subs {
		select {
		case ch <- stream:
		default: // a pending hint covers this one, unless it is typing-only and this one is a stream change
			if stream {
				select {
				case <-ch:
				default:
				}
				ch <- true // every sender holds w.mu, so the slot stays free
			}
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
