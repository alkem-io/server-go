package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"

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
		return bound.wakeOwnSyncs(ctx)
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
func (s *BoundStore) readUnread(ctx context.Context, reader uuid.UUID, rooms []uuid.UUID, coverMentions bool) (map[[2]uuid.UUID]unreadCount, error) {
	actors := make([]uuid.UUID, len(rooms))
	for i := range actors {
		actors[i] = reader
	}
	readers, err := s.pushReaders(ctx, actors, rooms)
	if err != nil {
		return nil, err
	}
	return s.countUnread(ctx, reader, rooms, readers, false, coverMentions)
}

// countUnread counts the reader's unread events in the rooms under their push rules, by room and, byThread, by thread
// lane (#375). Each unread row is decoded as the intake decodes a new event and judged once; a room without the reader's
// state counts nothing. coverMentions leaves out the messages a mention push already told the reader of: only a group
// chat's push digest asks for it.
func (s *BoundStore) countUnread(ctx context.Context, reader uuid.UUID, rooms []uuid.UUID, readers map[[2]uuid.UUID]pushReader,
	byThread, coverMentions bool) (map[[2]uuid.UUID]unreadCount, error) {
	rows, err := s.q.NativeSyncUnread(ctx, sqlc.NativeSyncUnreadParams{Recipient: reader, Rooms: rooms, CallTypes: kind.MatrixCallTypes})
	if err == nil && coverMentions {
		rows, err = s.uncoveredRows(ctx, reader, rows)
	}
	if err != nil {
		return nil, fmt.Errorf("read Matrix unread counts: %w", err)
	}
	events := make([]kind.StoredEvent, len(rows))
	asking, messaging := map[[2]uuid.UUID]bool{}, map[uuid.UUID]bool{} // the senders whose events ask to notify the room
	for i, row := range rows {
		if events[i], err = kind.DecodeStoredEvent(row.Kind, row.Payload); err != nil {
			return nil, err
		}
		if events[i].AsksRoom() {
			asking[[2]uuid.UUID{row.RoomID, row.SenderID}] = true
			messaging[row.RoomID] = readers[[2]uuid.UUID{reader, row.RoomID}].messaging
		}
	}
	notifies, err := s.notifiersOf(ctx, asking, messaging)
	if err != nil {
		return nil, err
	}
	counts := make(map[[2]uuid.UUID]unreadCount)
	for i, row := range rows {
		r, read := readers[[2]uuid.UUID{reader, row.RoomID}]
		actions := r.count(events[i], reader, notifies[[2]uuid.UUID{row.RoomID, row.SenderID}])
		if !read || !actions.Notify {
			continue
		}
		key := [2]uuid.UUID{row.RoomID, row.ThreadRoot}
		if !byThread || row.Kind == "call_notify" {
			key[1] = uuid.Nil
		}
		count := counts[key]
		count.Notifications++
		if actions.Highlight {
			count.Highlights++
		}
		if row.Kind == "call_notify" {
			count.calls++
		}
		counts[key] = count
	}
	return counts, nil
}

// mentionCoverDays is how long a mention push keeps its message out of the push digest: "a mention unread for more than
// 7 days counts in the push digest again" (S29-GROUP-MENTION-APP-PUSH, public server-go #367).
const mentionCoverDays = 7

// uncoveredRows drops the unread rows whose message a mention push reached the reader with, read as one set.
func (s *BoundStore) uncoveredRows(ctx context.Context, reader uuid.UUID, rows []sqlc.NativeSyncUnreadRow) ([]sqlc.NativeSyncUnreadRow, error) {
	if len(rows) == 0 {
		return rows, nil
	}
	messages := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		messages[i] = row.MessageID
	}
	covered, err := s.q.CoveredMentionPushes(ctx, sqlc.CoveredMentionPushesParams{Recipient: reader, WindowDays: mentionCoverDays, Messages: messages})
	skip := make(map[uuid.UUID]bool, len(covered))
	for _, id := range covered {
		skip[id] = true
	}
	return slices.DeleteFunc(rows, func(row sqlc.NativeSyncUnreadRow) bool { return skip[row.MessageID] }), err
}

// count is what the reader's rules say of an unread event. A ringing call signal or a legacy invite counts once,
// whatever its m.mentions and its end, unless the room is muted or an enabled master rule silences everything
// (S29-PUSH-RINGS-COUNT-AS-USER-RULED); any other call signal does not count.
func (r pushReader) count(event kind.StoredEvent, reader uuid.UUID, senderNotifies bool) kind.PushActions {
	if slices.Contains(kind.MatrixCallTypes, event.Type) {
		return kind.PushActions{Notify: (event.Type == kind.MatrixCallInvite || event.Ring.Rings) && r.rules.CountsRing(r.room)}
	}
	event.MentionsMe = slices.Contains(event.Mentioned, reader)
	event.OneToOne, event.SenderNotifies = r.oneToOne, senderNotifies
	return r.rules.Outcome(event.PushEvent, r.room)
}

// notifiersOf is which (room, sender) pairs may notify the room as a whole: a sender whose power level reaches the
// room's notifications.room level, by the rule that projects the power levels clients read from the room's holders. A
// holder's credential on the room is live, so a member whose membership lapsed holds nothing there.
func (s *BoundStore) notifiersOf(ctx context.Context, pairs map[[2]uuid.UUID]bool, messaging map[uuid.UUID]bool) (map[[2]uuid.UUID]bool, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	var rooms []NativeRosterRoom
	for pair := range pairs {
		if !slices.ContainsFunc(rooms, func(r NativeRosterRoom) bool { return r.Room == pair[0] }) {
			rooms = append(rooms, NativeRosterRoom{Room: pair[0], Messaging: messaging[pair[0]]})
		}
	}
	holders, err := ReadNativeRosterHolders(ctx, s, rooms)
	if err != nil {
		return nil, err
	}
	held := make(map[[2]uuid.UUID][]string)
	for _, holder := range holders {
		if key := [2]uuid.UUID{holder.Room, holder.Actor}; pairs[key] {
			held[key] = append(held[key], holder.Privilege)
		}
	}
	notifies := make(map[[2]uuid.UUID]bool, len(held))
	for key, privileges := range held {
		notifies[key] = app.NativeNotifiesRoom(privileges, messaging[key[0]])
	}
	return notifies, nil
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
		unread, err := bound.readUnread(ctx, owner, ids, false)
		for _, count := range unread {
			if count.Notifications > 0 {
				counts.Unread++
			}
			counts.MissedCalls += count.calls
		}
		return counts, err
	})
}
