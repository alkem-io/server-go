package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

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
		tags, err := decodeMatrixRoomTags(rows[0].Value)
		if err != nil {
			return nil, err
		}
		return tags.public()
	})
}

func (s *Store) SetMatrixRoomTag(ctx context.Context, room uuid.UUID, tag string, value *app.MatrixRoomTag) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		if err := requireRoomAccountDataRead(ctx, bound, room, value == nil); err != nil {
			return err
		}
		kind, err := actorStateKind(ctx, bound, "room_tags")
		if err != nil {
			return err
		}
		if err := bound.changeMatrixRoomTag(ctx, room, kind, tag, value); err != nil {
			return err
		}
		// The reader's tags ride with the room; a mute or room rule changes the push rules and counts of every sync.
		if err := bound.q.MarkRoomChanges(ctx, []uuid.UUID{room}); err != nil || !strings.HasPrefix(tag, app.InternalRoomTagPrefix) {
			return err
		}
		return bound.wakeOwnSyncs(ctx)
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
		return bound.wakeOwnSyncs(ctx)
	})
}

// wakeOwnSyncs wakes the acting reader's own waiting syncs on commit, and nobody else's.
func (s *BoundStore) wakeOwnSyncs(ctx context.Context) error {
	return s.q.NotifyConversationUpdate(ctx, sqlc.NotifyConversationUpdateParams{
		RoomID: app.VerdictActor(ctx), WakeChannel: pgscope.NativeStreamChannel,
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

// pushRoom is the reader's push level of the room: its mute and its room rule.
func (t matrixRoomTags) pushRoom() kind.PushRoom {
	_, muted := t.Tags[app.MatrixMutedTag]
	return kind.PushRoom{Muted: muted, Rule: t.Tags[app.MatrixRoomRuleTag].Actions}
}

// public is the tags as clients read them, without Core's own (#453).
func (t matrixRoomTags) public() (json.RawMessage, error) {
	maps.DeleteFunc(t.Tags, func(tag string, _ app.MatrixRoomTag) bool { return strings.HasPrefix(tag, app.InternalRoomTagPrefix) })
	return json.Marshal(t)
}

func (s *BoundStore) changeMatrixRoomTag(ctx context.Context, room, kind uuid.UUID, tag string, value *app.MatrixRoomTag) error {
	return s.updateActorState(ctx, kind, room.String(), func(previous []byte) ([]byte, error) {
		tags := matrixRoomTags{Tags: map[string]app.MatrixRoomTag{}}
		if previous != nil {
			var err error
			if tags, err = decodeMatrixRoomTags(previous); err != nil {
				return nil, err
			}
		}
		if value == nil {
			if _, exists := tags.Tags[tag]; !exists {
				return nil, domain.ErrNotFound
			}
			delete(tags.Tags, tag)
		} else {
			tags.Tags[tag] = *value
		}
		return json.Marshal(tags)
	})
}

// updateActorState rewrites the bound actor's state of the kind and key from its stored value (nil when none), writing
// only over the value it read and reading again when another write came first, so concurrent edits are all kept.
func (s *BoundStore) updateActorState(ctx context.Context, kind uuid.UUID, key string, change func(previous []byte) ([]byte, error)) error {
	for {
		rows, err := s.q.ReadActorState(ctx, sqlc.ReadActorStateParams{Kind: kind, Key: key})
		if err != nil {
			return err
		}
		var previous []byte
		if len(rows) > 0 {
			previous = rows[0]
		}
		encoded, err := change(previous)
		if err != nil {
			return err
		}
		var changed int64
		if previous == nil {
			changed, err = s.q.CreateMatrixActorState(ctx, sqlc.CreateMatrixActorStateParams{Kind: kind, Key: key, Value: encoded})
		} else {
			changed, err = s.q.UpdateMatrixActorState(ctx, sqlc.UpdateMatrixActorStateParams{
				Key: key, Kind: kind, Value: encoded, Previous: previous,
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
