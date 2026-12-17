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

// waitForSync reports whether the wait timed out and what the wake may have changed. A timeout reads everything
// again: an unchanged room's time-only expiry shows there.
func waitForSync(ctx context.Context, wake <-chan app.SyncWake, expiry <-chan time.Time) (timedOut bool, kind app.SyncWake, err error) {
	select {
	case <-ctx.Done():
		return false, 0, ctx.Err()
	case kind = <-wake:
		return false, kind, nil
	case <-expiry:
		return true, app.WakeAccess, nil
	}
}

// readAfter is the read a wake asks for: after a room wake, only the rooms of the last page with new rows.
func readAfter(req app.ConversationSyncRead, page *app.ConversationSyncPage, kind app.SyncWake) app.ConversationSyncRead {
	if kind == app.WakeRooms {
		req.Prior = page
	}
	return req
}

// readClassicPage reads what the wake may have changed, then the typists of the conversation rooms: everything after
// an access wake, the rooms with new rows after a room wake, and the typists alone after a typing wake.
func (c *conversationRoutes) readClassicPage(ctx context.Context, req app.ConversationSyncRead, page app.ConversationSyncPage,
	kind app.SyncWake,
) (app.ConversationSyncPage, error) {
	if kind > app.WakeTyping {
		var err error
		if page, err = c.reader.ReadConversationSync(ctx, readAfter(req, &page, kind)); err != nil {
			return page, err
		}
	}
	if c.Typing == nil {
		return page, nil
	}
	ids := make([]uuid.UUID, 0, len(page.Rooms))
	for _, room := range page.Rooms {
		if !room.State.IsSpace {
			ids = append(ids, room.ID)
		}
	}
	var err error
	page.Typing, err = currentTyping(ctx, c.Typing, c.IDs, ids)
	return page, err
}

func currentTyping(ctx context.Context, typing app.SyncTyping, ids MatrixIDs, rooms []uuid.UUID) (map[uuid.UUID]json.RawMessage, error) {
	if len(rooms) == 0 {
		return nil, nil
	}
	selected, err := typing.Typists(ctx, rooms, time.Now())
	if err != nil {
		return nil, fmt.Errorf("read current typing: %w", err)
	}
	out := make(map[uuid.UUID]json.RawMessage, len(rooms))
	for _, room := range rooms {
		users := make([]string, 0, len(selected[room]))
		for _, actor := range selected[room] {
			users = append(users, ids.User(actor))
		}
		raw, err := json.Marshal(map[string][]string{"user_ids": users})
		if err != nil {
			return nil, err
		}
		out[room] = raw
	}
	return out, nil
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
