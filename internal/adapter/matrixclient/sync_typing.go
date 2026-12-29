package matrixclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

const typingEventType = "m.typing"

// waitForSync reports whether the wait timed out and whether the snapshot must be read again: a wake for typing
// alone, or the expiry of a typist the last read showed, leaves it current. A timeout leaves the last read as the
// answer unless a wake is still pending when it fires; then one more read of the snapshot and the typists answers.
func waitForSync(ctx context.Context, wake <-chan bool, timeout, typistExpiry <-chan time.Time) (timedOut, reread bool, err error) {
	select {
	case <-ctx.Done():
		return false, false, ctx.Err()
	case reread = <-wake:
		return false, reread, nil
	case <-typistExpiry:
		return false, false, nil
	case <-timeout:
		select {
		case <-wake:
			return true, true, nil
		default:
			return true, false, nil
		}
	}
}

// timerAnswers reports whether the last read answers the poll: the timer ended the wait and no wake raced it. A wake
// that raced the timer sets wait to 0, so the one more read it asks for answers.
func timerAnswers(timedOut, reread bool, wait *time.Duration) bool {
	if timedOut && reread {
		*wait = 0
	}
	return timedOut && !reread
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
		read, err := c.reader.ReadConversationSync(ctx, req)
		if err != nil {
			return read, time.Time{}, err
		}
		page = keepLastRooms(page, read)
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

// keepLastRooms completes a woken read that read only some rooms again with the other rooms of the request's last read.
func keepLastRooms(last, read app.ConversationSyncPage) app.ConversationSyncPage {
	if read.Reread == nil {
		return read
	}
	fresh := make(map[uuid.UUID]app.ConversationSyncRoom, len(read.Rooms))
	for _, room := range read.Rooms {
		fresh[room.ID] = room
	}
	read.Rooms = slices.Clone(last.Rooms)
	for i, room := range read.Rooms {
		if room, ok := fresh[room.ID]; ok {
			read.Rooms[i] = room
		}
	}
	return read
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
