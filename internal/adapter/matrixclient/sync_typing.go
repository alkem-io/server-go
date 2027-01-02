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
// alone, or the expiry of a typist the last read showed, leaves it current. A timeout leaves the last read as the
// answer unless a wake is still pending when it fires; then one more read of the snapshot and the typists answers.
// The request gives its sync slot back for the wait and takes it again before it reads.
func waitForSync(ctx context.Context, wake <-chan bool, timeout, typistExpiry <-chan time.Time) (timedOut, reread bool, err error) {
	slot, _ := ctx.Value(heldSlotKey{}).(*heldSlot)
	slot.give()
	if timedOut, reread, err = awaitSync(ctx, wake, timeout, typistExpiry); err != nil {
		return false, false, err
	}
	return timedOut, reread, slot.take(ctx)
}

// pollSync is a sync's one wait, whatever its protocol or delivery (#22). step reads the position's news (from the
// database again when reread, otherwise only the typists) and says whether it has anything to send; final says that no
// wait follows, so step need not decide. Without news it waits for a wake of the reader's rooms, the earliest typist's
// expiry or the timeout, after which the last read answers.
func (c *conversationRoutes) pollSync(ctx context.Context, actor uuid.UUID, req *app.ConversationSyncRead, wait time.Duration,
	step func(ctx context.Context, reread, final bool) (send bool, typistsUntil time.Time, err error),
) error {
	var ready <-chan bool
	if req.Since != nil && wait > 0 {
		wake, watch, cancel := c.wakes.SubscribeActor(actor)
		ready, req.WatchRooms = wake, watch
		if req.SnapshotOnly {
			watch(nil)
		}
		defer cancel()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for reread := true; ; {
		final := wait == 0 || req.Since == nil
		send, typistsUntil, err := step(ctx, reread, final)
		if err != nil || send || final {
			return err
		}
		var timedOut bool
		if timedOut, reread, err = waitForSync(ctx, ready, timer.C, expiryOf(typistsUntil)); err != nil {
			return err
		}
		if timerAnswers(timedOut, reread, &wait) { // its position is the next start
			return nil
		}
	}
}

func awaitSync(ctx context.Context, wake <-chan bool, timeout, typistExpiry <-chan time.Time) (timedOut, reread bool, err error) {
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
