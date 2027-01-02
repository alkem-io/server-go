package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
)

// UpdateMatrixPushSettings applies change to the reader's account push rules with the keyed update, and wakes the
// reader's syncs with their direct and group rooms marked, so every device reads the rules and counts again (#375).
func (s *Store) UpdateMatrixPushSettings(ctx context.Context, change func(*kind.PushSettings) error) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		stateKind, err := actorStateKind(ctx, bound, "push_rules")
		if err != nil {
			return err
		}
		err = bound.updateActorState(ctx, stateKind, "", func(previous []byte) ([]byte, error) {
			var settings kind.PushSettings
			if previous != nil {
				if err := json.Unmarshal(previous, &settings); err != nil {
					return nil, fmt.Errorf("matrix push rules: %w", err)
				}
			}
			if err := change(&settings); err != nil {
				return nil, err
			}
			return json.Marshal(settings)
		})
		reader := app.VerdictActor(ctx)
		if err == nil {
			err = bound.q.MarkRoomChanges(ctx, []uuid.UUID{reader})
		}
		if err != nil {
			return err
		}
		return bound.q.NotifyConversationUpdate(ctx, sqlc.NotifyConversationUpdateParams{RoomID: reader, WakeChannel: pgscope.NativeStreamChannel})
	})
}

// pushReader is one reader's rules and their level of one room.
type pushReader struct {
	rules     kind.PushRules
	room      kind.PushRoom
	keywords  bool // an enabled keyword rule, which reads every body
	oneToOne  bool
	messaging bool // a direct or group room
}

// pushReaders reads each (reader, room) pair's push rules by key, compiling each reader's rules once.
func (s *BoundStore) pushReaders(ctx context.Context, actors, rooms []uuid.UUID) (map[[2]uuid.UUID]pushReader, error) {
	rows, err := s.q.PushRuleReaders(ctx, sqlc.PushRuleReadersParams{Actors: actors, Rooms: rooms})
	if err != nil {
		return nil, err
	}
	compiled := make(map[uuid.UUID]pushReader)
	readers := make(map[[2]uuid.UUID]pushReader, len(rows))
	for _, row := range rows {
		reader, seen := compiled[row.ActorID]
		if !seen {
			var settings kind.PushSettings
			if row.Rules != nil && json.Unmarshal(row.Rules, &settings) != nil {
				return nil, fmt.Errorf("matrix push rules of %s: invalid", row.ActorID)
			}
			reader = newPushReader(settings, row.ActorID, row.DisplayName)
			compiled[row.ActorID] = reader
		}
		if row.Tags != nil {
			tags, err := decodeMatrixRoomTags(row.Tags)
			if err != nil {
				return nil, err
			}
			reader.room = tags.pushRoom()
		}
		reader.oneToOne, reader.messaging = row.OneToOne, row.RoomKind == "direct" || row.RoomKind == "group"
		readers[[2]uuid.UUID{row.ActorID, row.RoomID}] = reader
	}
	return readers, nil
}

// newPushReader is a reader's rules compiled once, for every room they read.
func newPushReader(settings kind.PushSettings, actor uuid.UUID, displayName string) pushReader {
	return pushReader{rules: kind.NewPushRules(settings, actor, displayName),
		keywords: slices.ContainsFunc(settings.Content, func(rule kind.PushRule) bool { return rule.Enabled })}
}

// unreadCount is a room or thread lane's unread events counted under the reader's rules, with its rings.
type unreadCount struct {
	app.ConversationUnread
	calls int64
}

// readUnread counts one reader's unread events in the rooms, reading their state of each room first: the digest's and
// the gateway's count. A sync has that state already and counts with it.
func (s *BoundStore) readUnread(ctx context.Context, reader uuid.UUID, rooms []uuid.UUID, params sqlc.NativeSyncUnreadParams) (map[[2]uuid.UUID]unreadCount, error) {
	actors := make([]uuid.UUID, len(rooms))
	for i := range actors {
		actors[i] = reader
	}
	readers, err := s.pushReaders(ctx, actors, rooms)
	if err != nil {
		return nil, err
	}
	return s.countUnread(ctx, reader, rooms, readers, params)
}

// countUnread counts the reader's unread events in the rooms under their push rules, by room and thread lane (#375).
// The read groups the events by what the rules test, and each group is decided once.
func (s *BoundStore) countUnread(ctx context.Context, reader uuid.UUID, rooms []uuid.UUID, readers map[[2]uuid.UUID]pushReader,
	params sqlc.NativeSyncUnreadParams) (map[[2]uuid.UUID]unreadCount, error) {
	if len(readers) == 0 {
		return nil, nil
	}
	params.Recipient, params.Rooms = reader, rooms
	for _, r := range readers { // one reader's rules
		params.Bodies = r.keywords
		break
	}
	rows, err := s.q.NativeSyncUnread(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("read Matrix unread counts: %w", err)
	}
	var asking []NativeRosterRoom // the rooms where a counted event asks to notify the whole room
	for _, row := range rows {
		if row.Notifier != uuid.Nil && !slices.ContainsFunc(asking, func(r NativeRosterRoom) bool { return r.Room == row.RoomID }) {
			asking = append(asking, NativeRosterRoom{Room: row.RoomID, Messaging: readers[[2]uuid.UUID{reader, row.RoomID}].messaging})
		}
	}
	notifies, err := s.notifiersOf(ctx, asking)
	if err != nil {
		return nil, err
	}
	counts := make(map[[2]uuid.UUID]unreadCount)
	for _, row := range rows {
		r, read := readers[[2]uuid.UUID{reader, row.RoomID}]
		actions := r.count(row, notifies[[2]uuid.UUID{row.RoomID, row.Notifier}])
		if !read || !actions.Notify {
			continue
		}
		key := [2]uuid.UUID{row.RoomID, row.ThreadRoot}
		count := counts[key]
		count.Notifications += row.Events
		if actions.Highlight {
			count.Highlights += row.Events
		}
		if row.Kind == "call_notify" {
			count.calls += row.Events
		}
		counts[key] = count
	}
	return counts, nil
}

// count is what the reader's rules say of a counted group. An incoming ring counts once, whatever its m.mentions
// (S29-PUSH-RINGS-COUNT-AS-USER-RULED).
func (r pushReader) count(row sqlc.NativeSyncUnreadRow, senderNotifies bool) kind.PushActions {
	switch {
	case row.CallType == app.MatrixCallInvite:
		return r.rules.Outcome(kind.PushEvent{Type: app.MatrixCallInvite}, r.room)
	case row.Kind == "call_notify":
		return kind.PushActions{Notify: app.MatrixRings(row.CallType, row.NotifyType, row.NotificationType) && r.rules.CountsRing(r.room)}
	}
	return r.rules.Outcome(kind.PushEvent{Type: unreadTypes[row.Kind], Notice: row.Notice, Edit: row.Kind == "replace", Body: row.Body,
		HasMentions: row.HasMentions, MentionsMe: row.MentionsMe, RoomMention: row.RoomMention,
		OneToOne: r.oneToOne, SenderNotifies: senderNotifies}, r.room)
}

// unreadTypes is the Matrix event type of each counted row kind.
var unreadTypes = map[string]string{"text": "m.room.message", "media": "m.room.message", "replace": "m.room.message",
	"member": "m.room.member", "reaction": "m.reaction"}

// notifiersOf is who may notify each room as a whole: a member whose power level reaches the room's notifications.room
// level, which DELETE_MESSAGE gives, and GRANT in a direct or group room (the power levels clients read).
func (s *BoundStore) notifiersOf(ctx context.Context, rooms []NativeRosterRoom) (map[[2]uuid.UUID]bool, error) {
	if len(rooms) == 0 {
		return nil, nil
	}
	holders, err := ReadNativeRosterHolders(ctx, s, rooms)
	notifies := make(map[[2]uuid.UUID]bool, len(holders))
	for _, holder := range holders {
		messaging := slices.ContainsFunc(rooms, func(r NativeRosterRoom) bool { return r.Room == holder.Room && r.Messaging })
		if holder.Privilege == "DELETE_MESSAGE" || holder.Privilege == "GRANT" && messaging {
			notifies[[2]uuid.UUID{holder.Room, holder.Actor}] = true
		}
	}
	return notifies, err
}

// MatrixPushCounts is what a pusher's gateway is told at the send: the owner's direct and group rooms with unread
// notifications and their unread rings, counted as their syncs count them.
func (s *Store) MatrixPushCounts(ctx context.Context, owner uuid.UUID) (app.MatrixPushCounts, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.MatrixPushCounts, error) {
		var counts app.MatrixPushCounts
		rooms, err := bound.q.NotificationDigestRooms(ctx, sqlc.NotificationDigestRoomsParams{Recipient: owner, RoomKinds: []string{"direct", "group"},
			Purpose: kind.ChatPusherPurpose, Privilege: digestPrivilege})
		if err != nil || len(rooms) == 0 {
			return counts, err
		}
		ids := make([]uuid.UUID, len(rooms))
		for i, room := range rooms {
			ids[i] = room.ID
		}
		unread, err := bound.readUnread(ctx, owner, ids, sqlc.NativeSyncUnreadParams{CallTypes: app.MatrixCallTypes})
		for _, count := range unread {
			if count.Notifications > 0 {
				counts.Unread++
			}
			counts.MissedCalls += count.calls
		}
		return counts, err
	})
}
