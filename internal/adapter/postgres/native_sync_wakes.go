package postgres

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
)

// NativeStreamWakes implements app.SyncWakes: the process's one listener on the stream-head channel (the declared
// pgscope.Listen capability) fans each wake out to every current waiter. Lost notifications are harmless because
// waiters poll; a dropped connection is re-established.
type NativeStreamWakes struct {
	source *pgscope.Source
	logger *zap.Logger
	mu     sync.Mutex
	subs   map[chan struct{}]struct{}
}

func NewNativeStreamWakes(source *pgscope.Source, logger *zap.Logger) *NativeStreamWakes {
	return &NativeStreamWakes{source: source, logger: logger, subs: map[chan struct{}]struct{}{}}
}

func (w *NativeStreamWakes) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	w.mu.Lock()
	w.subs[ch] = struct{}{}
	w.mu.Unlock()
	return ch, func() {
		w.mu.Lock()
		delete(w.subs, ch)
		w.mu.Unlock()
	}
}

func (w *NativeStreamWakes) broadcast() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for ch := range w.subs {
		select {
		case ch <- struct{}{}:
		default: // a pending wake already covers this one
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
