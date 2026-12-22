package matrixclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

const typingEventType = "m.typing"

// waitForSync reports whether the wait timed out and whether the snapshot must be read again: a wake for typing
// alone, or the expiry of a typist the last read showed, leaves it current.
func waitForSync(ctx context.Context, wake <-chan bool, timeout, typistExpiry <-chan time.Time) (timedOut, reread bool, err error) {
	select {
	case <-ctx.Done():
		return false, false, ctx.Err()
	case reread = <-wake:
		return false, reread, nil
	case <-typistExpiry:
		return false, false, nil
	case <-timeout:
		return true, true, nil
	}
}

// expiryOf fires when the earliest typist of a read expires, since nothing publishes an expiry; nil when nobody types.
func expiryOf(until time.Time) <-chan time.Time {
	if until.IsZero() {
		return nil
	}
	return time.After(time.Until(until))
}

// readClassicPage reads the snapshot and the typists of its conversation rooms. After a wake for typing alone
// (reread false) the snapshot in page stands and only the typists are read, from the typing store.
func (c *conversationRoutes) readClassicPage(ctx context.Context, req app.ConversationSyncRead, page app.ConversationSyncPage,
	reread bool,
) (_ app.ConversationSyncPage, typistsUntil time.Time, err error) {
	if reread {
		if page, err = c.reader.ReadConversationSync(ctx, req); err != nil {
			return page, time.Time{}, err
		}
	}
	if c.Typing == nil {
		return page, time.Time{}, nil
	}
	ids := make([]uuid.UUID, 0, len(page.Rooms))
	for _, room := range page.Rooms {
		if !room.State.IsSpace {
			ids = append(ids, room.ID)
		}
	}
	page.Typing, typistsUntil, err = currentTyping(ctx, c.Typing, c.IDs, ids)
	return page, typistsUntil, err
}

func currentTyping(ctx context.Context, typing app.SyncTyping, ids MatrixIDs, rooms []uuid.UUID) (map[uuid.UUID]json.RawMessage, time.Time, error) {
	if len(rooms) == 0 {
		return nil, time.Time{}, nil
	}
	selected, until, err := typing.Typists(ctx, rooms, time.Now())
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("read current typing: %w", err)
	}
	out := make(map[uuid.UUID]json.RawMessage, len(rooms))
	for _, room := range rooms {
		users := make([]string, 0, len(selected[room]))
		for _, actor := range selected[room] {
			users = append(users, ids.User(actor))
		}
		raw, err := json.Marshal(map[string][]string{"user_ids": users})
		if err != nil {
			return nil, time.Time{}, err
		}
		out[room] = raw
	}
	return out, until, nil
}

func (d *syncDelivery) hasTypingChange(current map[uuid.UUID]json.RawMessage) bool {
	if d == nil {
		return false
	}
	for room, content := range current {
		sum := sha256.Sum256(content)
		hash := hex.EncodeToString(sum[:])
		for _, key := range d.old[room] {
			if key.Type == typingEventType && key.Hash != hash {
				return true
			}
		}
	}
	return false
}
