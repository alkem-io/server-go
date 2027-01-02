package matrixclient

import (
	"context"
	"net/http"
	"strings"
)

// SyncSlots are MATRIX_SYNC_DB_SLOTS, sized so that even on a busy system one database connection stays free for
// the rest of Core. A request on a path that reads the conversation snapshot holds one slot while it works, from its
// admission to its answer, and none while a sync waits for news. A request runs its statements one after another, so
// the requests holding slots hold at most that many database connections. Waiting for a slot ends only with the request.
type SyncSlots chan struct{}

type heldSlotKey struct{}

// heldSlot is the slot one request holds; only that request's goroutine uses it.
type heldSlot struct {
	slots SyncSlots
	held  bool
}

// Middleware serves a request on a slotted path, as path names it, holding a slot.
func (s SyncSlots) Middleware(path func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !slottedPath(path(r)) {
				next.ServeHTTP(w, r)
				return
			}
			slot := &heldSlot{slots: s}
			if slot.take(r.Context()) != nil {
				return // the request ended while it waited: nobody reads an answer
			}
			defer slot.give()
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), heldSlotKey{}, slot)))
		})
	}
}

func (h *heldSlot) take(ctx context.Context) error {
	if h == nil {
		return nil
	}
	select {
	case h.slots <- struct{}{}:
		h.held = true
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *heldSlot) give() {
	if h != nil && h.held {
		h.held = false
		<-h.slots
	}
}

// slottedPath reports a Matrix client path whose handler reads the conversation snapshot: both syncs, the sync stream,
// the joined rooms, m.direct and a room's history.
func slottedPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/_matrix/client")
	return ok && (rest == "/v3/sync" || rest == slidingSyncPath || rest == syncStreamPath || rest == "/v3/joined_rooms" ||
		strings.HasPrefix(rest, "/v3/user/") && strings.HasSuffix(rest, "/account_data/"+directAccountDataType) ||
		strings.HasPrefix(rest, "/v3/rooms/") && strings.HasSuffix(rest, "/messages"))
}
