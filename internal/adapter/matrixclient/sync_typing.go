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
// alone leaves it current.
func waitForSync(ctx context.Context, wake <-chan bool, expiry <-chan time.Time) (timedOut, reread bool, err error) {
	select {
	case <-ctx.Done():
		return false, false, ctx.Err()
	case reread = <-wake:
		return false, reread, nil
	case <-expiry:
		return true, true, nil
	}
}

// readClassicPage reads the snapshot and the typists of its conversation rooms. After a wake for typing alone
// (reread false) the snapshot in page stands and only the typists are read, from the typing store.
func (c *conversationRoutes) readClassicPage(ctx context.Context, req app.ConversationSyncRead, page app.ConversationSyncPage,
	reread bool,
) (app.ConversationSyncPage, error) {
	if reread {
		var err error
		if page, err = c.reader.ReadConversationSync(ctx, req); err != nil {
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
