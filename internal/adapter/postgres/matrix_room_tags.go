package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

func (s *Store) ReadMatrixRoomTags(ctx context.Context, room uuid.UUID) (json.RawMessage, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (json.RawMessage, error) {
		if err := requireRoomAccountDataRead(ctx, bound, room, false); err != nil {
			return nil, err
		}
		rows, err := readNativeRoomTags(ctx, bound, []uuid.UUID{room})
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return json.RawMessage(`{"tags":{}}`), nil
		}
		return wireRoomTags(rows[0].Value)
	})
}

// wireRoomTags is a room's tags as clients see them: without the notification-level tags, which reach the wire only as
// their push rules (#375, #453; client-web reads the mute as its override rule since client-web #10984).
func wireRoomTags(stored json.RawMessage) (json.RawMessage, error) {
	tags, err := decodeMatrixRoomTags(stored)
	if err != nil {
		return nil, err
	}
	internal := false
	for _, tag := range app.MatrixNotificationTags {
		_, found := tags.Tags[tag]
		internal = internal || found
		delete(tags.Tags, tag)
	}
	if !internal {
		return stored, nil
	}
	return json.Marshal(tags)
}

// roomRuleTags are the two stored forms of a room's one room rule: setting either clears the other, clearing clears both.
var roomRuleTags = []string{app.MatrixMentionsOnlyTag, app.MatrixAllMessagesTag}

func (s *Store) SetMatrixRoomTag(ctx context.Context, room uuid.UUID, tag string, value *app.MatrixRoomTag) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		if err := requireRoomAccountDataRead(ctx, bound, room, value == nil); err != nil {
			return err
		}
		kind, err := actorStateKind(ctx, bound, "room_tags")
		if err != nil {
			return err
		}
		if err := bound.changeMatrixRoomRule(ctx, room, kind, tag, value); err != nil {
			return err
		}
		if err := bound.q.MarkRoomChanges(ctx, []uuid.UUID{room}); err != nil || !slices.Contains(app.MatrixNotificationTags, tag) { // the reader's tags ride with the room
			return err
		}
		// A notification level changes the reader's push rules and counts on every device.
		return bound.q.NotifyConversationUpdate(ctx, sqlc.NotifyConversationUpdateParams{
			RoomID: app.VerdictActor(ctx), WakeChannel: pgscope.NativeStreamChannel,
		})
	})
}

// ReadMatrixMarkedUnread is the reader's m.marked_unread content for a room it may read, nil when it never set one.
func (s *Store) ReadMatrixMarkedUnread(ctx context.Context, room uuid.UUID) (json.RawMessage, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (json.RawMessage, error) {
		if err := requireRoomAccountDataRead(ctx, bound, room, false); err != nil {
			return nil, err
		}
		kind, err := actorStateKind(ctx, bound, "marked_unread")
		if err != nil {
			return nil, err
		}
		rows, err := bound.q.ReadNativeRoomAccountData(ctx, sqlc.ReadNativeRoomAccountDataParams{Rooms: []uuid.UUID{room}, Kind: kind})
		if err != nil || len(rows) == 0 {
			return nil, err
		}
		return rows[0].Value, nil
	})
}

// SetMatrixMarkedUnread keeps the reader's m.marked_unread content for a room it may read, and wakes the reader's own
// syncs, as a mute does, so that its other devices show the flag.
func (s *Store) SetMatrixMarkedUnread(ctx context.Context, room uuid.UUID, value json.RawMessage) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		if err := requireRoomAccountDataRead(ctx, bound, room, false); err != nil {
			return err
		}
		if err := bound.setMatrixPreference(ctx, "marked_unread", room.String(), value); err != nil {
			return err
		}
		if err := bound.q.MarkRoomChanges(ctx, []uuid.UUID{room}); err != nil { // the flag rides with the room
			return err
		}
		return bound.q.NotifyConversationUpdate(ctx, sqlc.NotifyConversationUpdateParams{
			RoomID: app.VerdictActor(ctx), WakeChannel: pgscope.NativeStreamChannel,
		})
	})
}

type matrixRoomTags struct {
	Tags map[string]app.MatrixRoomTag `json:"tags"`
}

func decodeMatrixRoomTags(raw []byte) (matrixRoomTags, error) {
	var value matrixRoomTags
	if err := json.Unmarshal(raw, &value); err != nil || value.Tags == nil {
		return matrixRoomTags{}, fmt.Errorf("invalid stored room tags: %w", domain.ErrInvalid)
	}
	return value, nil
}

// changeMatrixRoomRule sets or clears a tag in one compare-and-swap write of the reader's whole room-tag row. A room
// rule's tag clears the rule's other form in that same write, and clearing finds either form, so the row holds at most
// one room rule whatever writes race, and the last one committed wins (#450). A lost swap reads and writes again.
func (s *BoundStore) changeMatrixRoomRule(ctx context.Context, room, kind uuid.UUID, tag string, value *app.MatrixRoomTag) error {
	forms := []string{tag}
	if slices.Contains(roomRuleTags, tag) {
		forms = roomRuleTags
	}
	query := sqlc.ReadNativeRoomAccountDataParams{Rooms: []uuid.UUID{room}, Kind: kind}
	for {
		rows, err := s.q.ReadNativeRoomAccountData(ctx, query)
		if err != nil {
			return err
		}
		var previous []byte
		tags := matrixRoomTags{Tags: map[string]app.MatrixRoomTag{}}
		if len(rows) > 0 {
			previous = rows[0].Value
			tags, err = decodeMatrixRoomTags(previous)
			if err != nil {
				return err
			}
		}
		found := false
		for _, form := range forms {
			_, held := tags.Tags[form]
			found = found || held
			delete(tags.Tags, form)
		}
		if value != nil {
			tags.Tags[tag] = *value
		} else if !found {
			return domain.ErrNotFound
		}
		encoded, err := json.Marshal(tags)
		if err != nil {
			return domain.ErrInvalid
		}
		var changed int64
		if previous == nil {
			changed, err = s.q.CreateMatrixActorState(ctx, sqlc.CreateMatrixActorStateParams{Kind: kind, Key: room, Value: encoded})
		} else {
			changed, err = s.q.UpdateMatrixActorState(ctx, sqlc.UpdateMatrixActorStateParams{
				Key: room, Kind: kind, Value: encoded, Previous: previous,
			})
		}
		if err != nil || changed > 0 {
			return err
		}
	}
}

// requireRoomAccountDataRead asks for READ on the room before the reader's tags or marked-unread flag there are read or
// written. Removing a tag the actor holds asks nothing of the room: it may have become unreadable since the tag was set,
// and a stale tag, a mute above all, must not outlive the access.
func requireRoomAccountDataRead(ctx context.Context, bound *BoundStore, room uuid.UUID, removing bool) error {
	if app.ActorFrom(ctx).Anonymous {
		return domain.ErrForbidden
	}
	if removing {
		return nil
	}
	allowed, err := bound.q.MatrixRoomTagReadable(ctx, room)
	if err != nil {
		return err
	}
	if !allowed {
		return domain.ErrForbidden
	}
	return nil
}

func readNativeRoomTags(ctx context.Context, bound *BoundStore, rooms []uuid.UUID) ([]sqlc.ReadNativeRoomAccountDataRow, error) {
	kind, err := actorStateKind(ctx, bound, "room_tags")
	if err != nil {
		return nil, err
	}
	return bound.q.ReadNativeRoomAccountData(ctx, sqlc.ReadNativeRoomAccountDataParams{Rooms: rooms, Kind: kind})
}

// actorStateKind is the declared actor-state kind of a reader's per-room account data: room_tags or marked_unread.
func actorStateKind(ctx context.Context, bound *BoundStore, name string) (uuid.UUID, error) {
	kind, err := bound.q.NativeMatrixPreferenceBinding(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("matrix %s: %w", name, domain.ErrKindUnbound)
	}
	return kind, err
}

// ChangeMatrixPushSettings applies change to the reader's account-level push settings, compared and swapped as a room's
// tags are, and wakes the reader's syncs so every device reads the new rules (#375). It marks the reader's direct and
// group rooms, so a continuing classic sync counts their unread events again under the new rules (#325, #450).
func (s *Store) ChangeMatrixPushSettings(ctx context.Context, change func(*kind.PushSettings) error) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		reader := app.VerdictActor(ctx)
		stateKind, err := actorStateKind(ctx, bound, "push_rules")
		if err != nil {
			return err
		}
		for changed := int64(0); changed == 0; {
			rows, err := bound.q.ReadNativeRoomAccountData(ctx, sqlc.ReadNativeRoomAccountDataParams{Rooms: []uuid.UUID{reader}, Kind: stateKind})
			if err != nil {
				return err
			}
			var settings kind.PushSettings
			if len(rows) > 0 {
				if err := json.Unmarshal(rows[0].Value, &settings); err != nil {
					return fmt.Errorf("matrix push settings: %w", err)
				}
			}
			if err := change(&settings); err != nil {
				return err
			}
			encoded, err := json.Marshal(settings)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				changed, err = bound.q.CreateMatrixActorState(ctx, sqlc.CreateMatrixActorStateParams{Kind: stateKind, Key: reader, Value: encoded})
			} else {
				changed, err = bound.q.UpdateMatrixActorState(ctx, sqlc.UpdateMatrixActorStateParams{
					Key: reader, Kind: stateKind, Value: encoded, Previous: rows[0].Value,
				})
			}
			if err != nil {
				return err
			}
		}
		if err := bound.q.MarkRoomChanges(ctx, []uuid.UUID{reader}); err != nil {
			return err
		}
		return bound.q.NotifyConversationUpdate(ctx, sqlc.NotifyConversationUpdateParams{RoomID: reader, WakeChannel: pgscope.NativeStreamChannel})
	})
}

// readPushSettings is each actor's account-level push settings in one keyed read; an actor without any has none.
func (s *BoundStore) readPushSettings(ctx context.Context, actors []uuid.UUID) (map[uuid.UUID]kind.PushSettings, error) {
	actors = slices.Compact(slices.SortedFunc(slices.Values(actors), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }))
	rows, err := s.q.MatrixActorStateForPairs(ctx, sqlc.MatrixActorStateForPairsParams{Actors: actors, Rooms: actors, Name: "push_rules"})
	if err != nil {
		return nil, err
	}
	settings := make(map[uuid.UUID]kind.PushSettings, len(rows))
	for _, row := range rows {
		var value kind.PushSettings
		if err := json.Unmarshal(row.Value, &value); err != nil {
			return nil, fmt.Errorf("matrix push settings: %w", err)
		}
		settings[row.ActorID] = value
	}
	return settings, nil
}
