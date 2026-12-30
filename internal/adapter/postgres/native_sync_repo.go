package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

func (s *Store) ReadMatrixPreferences(ctx context.Context) (map[string]json.RawMessage, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[string]json.RawMessage, error) {
		var page app.ConversationSyncPage
		err := bound.readMatrixAccountData(ctx, &page, sqlc.NativeMatrixPreferencesParams{Preferences: true})
		return page.Preferences, err
	})
}

func (s *Store) ReadMatrixPushState(ctx context.Context) (app.ConversationSyncPage, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.ConversationSyncPage, error) {
		var page app.ConversationSyncPage
		err := bound.readMatrixAccountData(ctx, &page, sqlc.NativeMatrixPreferencesParams{GlobalTags: true})
		return page, err
	})
}

func (s *BoundStore) readMatrixAccountData(ctx context.Context, page *app.ConversationSyncPage, params sqlc.NativeMatrixPreferencesParams) error {
	if params.Preferences {
		device, err := matrixPreferenceDevice(ctx)
		if err != nil {
			return err
		}
		params.Device = device
	}
	rows, err := s.q.NativeMatrixPreferences(ctx, params)
	if err != nil {
		return fmt.Errorf("read matrix preferences and room tags: %w", err)
	}
	if params.Preferences {
		page.Preferences = make(map[string]json.RawMessage, len(rows))
	}
	if params.GlobalTags {
		page.MutedRooms, page.MentionsOnlyRooms, page.AllMessagesRooms, page.QuietRooms = []uuid.UUID{}, []uuid.UUID{}, []uuid.UUID{}, []uuid.UUID{}
	}
	indices := make(map[uuid.UUID]int, len(page.Rooms))
	for i, room := range page.Rooms {
		indices[room.ID] = i
	}
	for _, row := range rows {
		switch row.Name {
		case "marked_unread":
			if i, joined := indices[*row.Room]; joined {
				page.Rooms[i].MarkedUnread = row.Value
			}
		case "room_tags":
			if err := readRoomTagsRow(page, indices, row, params.GlobalTags); err != nil {
				return err
			}
		case "push_rules":
			if err := json.Unmarshal(row.Value, &page.PushSettings); err != nil {
				return fmt.Errorf("matrix push settings: %w", err)
			}
		default:
			page.Preferences[row.Name] = row.Value
		}
	}
	return nil
}

// readRoomTagsRow puts one room's tags on its joined room and, for a read of every tagged room, collects a mute.
func readRoomTagsRow(page *app.ConversationSyncPage, indices map[uuid.UUID]int, row sqlc.NativeMatrixPreferencesRow, global bool) error {
	if row.Room == nil {
		return fmt.Errorf("matrix room tags: %w", domain.ErrKindUnbound)
	}
	value, err := decodeMatrixRoomTags(row.Value)
	if err != nil {
		return err
	}
	if _, muted := value.Tags[app.MatrixMutedTag]; global && muted {
		page.MutedRooms = append(page.MutedRooms, *row.Room)
	}
	if _, mentions := value.Tags[app.MatrixMentionsOnlyTag]; global && mentions {
		page.MentionsOnlyRooms = append(page.MentionsOnlyRooms, *row.Room)
	}
	if rule, all := value.Tags[app.MatrixAllMessagesTag]; global && all {
		page.AllMessagesRooms = append(page.AllMessagesRooms, *row.Room)
		if rule.Quiet {
			page.QuietRooms = append(page.QuietRooms, *row.Room)
		}
	}
	if i, joined := indices[*row.Room]; joined {
		room := &page.Rooms[i]
		wire, err := wireRoomTags(row.Value)
		if err != nil {
			return err
		}
		room.TagData = wire
		room.Tags = make(map[string]bool, len(value.Tags))
		for tag := range value.Tags {
			room.Tags[tag] = true
		}
	}
	return nil
}

func matrixPreferenceDevice(ctx context.Context) (string, error) {
	identity, ok := app.MessageIdentityFrom(ctx)
	if !ok || identity.Transport != app.MessageTransportMatrix || app.ActorFrom(ctx).Anonymous {
		return "", domain.ErrForbidden
	}
	return identity.DeviceID, nil
}

func (s *Store) SetMatrixPreference(ctx context.Context, name string, value json.RawMessage) error {
	device, err := matrixPreferenceDevice(ctx)
	if err != nil {
		return err
	}
	stateKey := ""
	switch name {
	case "breadcrumbs", "recent_emoji", "web_settings", "chat_presence", "chat_folders":
	case "device_notifications":
		stateKey = device
	default:
		return domain.ErrNotFound
	}
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return bound.setMatrixPreference(ctx, name, stateKey, value)
	})
}

func (s *BoundStore) setMatrixPreference(ctx context.Context, name, stateKey string, value json.RawMessage) error {
	id, err := s.q.NativeMatrixPreferenceBinding(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrKindUnbound
	}
	if err != nil {
		return err
	}
	if err := s.schemas.Validate("native", name, value); err != nil {
		return fmt.Errorf("invalid matrix preference: %w", domain.ErrInvalid)
	}
	return s.q.SetNativeMatrixPreference(ctx, sqlc.SetNativeMatrixPreferenceParams{Kind: id, StateKey: stateKey, Value: value})
}

func (s *Store) SessionDeviceIdle(context.Context) (time.Duration, error) {
	return s.deployment.Matrix.Session.DeviceIdle, nil
}

// NativeSyncSnapshots implements app.SyncSnapshots over the one bounded read path (C1): each call reads through
// readers built over one read-only REPEATABLE READ transaction (MD §4) with the request's acting pair stamped once,
// released when fn returns. The readers' Store is bound to that transaction, so every read they make reuses it and
// none can step outside the snapshot.
type NativeSyncSnapshots struct {
	Store   *Store
	Readers func(*Store) app.SyncReaders
}

func (n NativeSyncSnapshots) Snapshot(ctx context.Context, fn func(context.Context, app.SyncReaders) error) error {
	return n.Store.WithReadTransactionOptions(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, bound *BoundStore) error {
		return fn(ctx, n.Readers(bound.Store))
	})
}

// ReadConversationSync takes the next sync token and all returned data from one authorized read snapshot.
func (s *Store) ReadConversationSync(ctx context.Context, req app.ConversationSyncRead) (app.ConversationSyncPage, error) {
	var page app.ConversationSyncPage
	limit := req.TimelineLimit()
	if limit < 0 {
		return page, domain.ErrInvalid
	}
	err := s.WithReadTransactionOptions(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, bound *BoundStore) error {
		if !req.OmitPosition || req.Since != nil {
			position, err := bound.q.NativeSyncConversationSnapshot(ctx)
			if err != nil {
				return fmt.Errorf("read conversation snapshot: %w", err)
			}
			page.Next = app.ConversationSnapshot{SystemIdentifier: position.SystemIdentifier, Timeline: position.TimelineID, Snapshot: position.Snapshot}
		}
		if req.SnapshotOnly {
			return nil // the encryption-only connection asks for no room data
		}
		var previous *string
		if page.Next.SameCluster(req.Since) {
			previous = &req.Since.Snapshot
		} else if req.After != nil && req.Since != nil {
			return domain.ErrInvalid
		}
		var err error
		page.Rooms, page.Reread, err = readPageRooms(ctx, bound, req, previous)
		if err != nil {
			return err
		}
		page.Left, err = readConversationLeaves(ctx, bound, req, previous)
		if err != nil {
			return err
		}
		if req.SelectRooms != nil {
			return readSlidingRooms(ctx, bound, req, &page, previous)
		}
		return readClassicRoomData(ctx, bound, req, &page, previous, limit)
	})
	return page, err
}

func readConversationAccountData(ctx context.Context, bound *BoundStore, req app.ConversationSyncRead, page *app.ConversationSyncPage) error {
	params := sqlc.NativeMatrixPreferencesParams{Preferences: req.Preferences, GlobalTags: req.Preferences && req.RoomTags}
	if req.RoomTags && !params.GlobalTags {
		for _, room := range page.Rooms {
			params.TagRooms = append(params.TagRooms, room.ID)
		}
	}
	if req.Preferences || len(params.TagRooms) > 0 {
		return bound.readMatrixAccountData(ctx, page, params)
	}
	return nil
}

func readClassicRoomData(ctx context.Context, bound *BoundStore, req app.ConversationSyncRead, page *app.ConversationSyncPage, since *string, limit int) error {
	if err := readConversationAccountData(ctx, bound, req, page); err != nil {
		return err
	}
	if req.After != nil {
		if len(page.Rooms) == 0 || limit == 0 {
			return nil
		}
		return readForwardHistory(ctx, bound, &page.Rooms[0], *req.After, since, limit)
	}
	rooms, kept := page.Rooms, []app.ConversationSyncRoom(nil) // the rooms read again come first (Reread)
	if page.Reread != nil {
		rooms, kept = page.Rooms[:len(page.Reread)], page.Rooms[len(page.Reread):]
	}
	changed, err := readChangedRooms(ctx, bound, rooms, since)
	if err != nil {
		return err
	}
	if err := readSyncTimelines(ctx, bound, req, rooms, since, limit, nil, changed); err != nil {
		return err
	}
	if req.Markers {
		if err := readSyncRoomMarkers(ctx, bound, rooms, since, nil, changed); err != nil {
			return err
		}
	}
	if req.Unread {
		if err := readConversationUnread(ctx, bound, page, rooms, req.ThreadUnread); err != nil {
			return err
		}
	}
	if req.Roster || req.PresenceWait > 0 {
		page.RoomFacts, err = readSyncRoomFacts(ctx, bound, rooms, req, nil, kept)
		return err
	}
	return nil
}

func readForwardHistory(ctx context.Context, bound *BoundStore, room *app.ConversationSyncRoom, after int64, since *string, limit int) error {
	rows, err := bound.q.NativeSyncConversationNeighbors(ctx, sqlc.NativeSyncConversationNeighborsParams{
		RoomID: room.ID, Position: after, AfterCount: int64(limit + 1), PreviousSnapshot: since,
	})
	if err != nil || len(rows) == 0 {
		return err
	}
	room.Limited = len(rows) > limit
	edges := make([]conversationEventEdge, min(len(rows), limit))
	for i, row := range rows[:len(edges)] {
		edges[len(edges)-1-i] = conversationEventEdge{id: row.ID}
	}
	room.Timeline, err = materializeConversationEdges(ctx, bound, room.ID, edges)
	return err
}

func readSyncTimelines(ctx context.Context, bound *BoundStore, req app.ConversationSyncRead, rooms []app.ConversationSyncRoom,
	since *string, limit int, windows map[uuid.UUID]app.ConversationSyncWindow, changed map[uuid.UUID]bool) error {
	params := sqlc.NativeSyncConversationTimelineParams{PreviousSnapshot: since, LiveSnapshot: since, BeforeTs: req.Before, LimitPerRoom: int64(limit + 1)}
	roomIndex := make(map[uuid.UUID]int, len(rooms))
	for i, room := range rooms {
		window := windows[room.ID]
		if room.State.IsSpace || max(limit, window.Limit) == 0 || changed != nil && !changed[room.ID] && !window.Fresh {
			continue
		}
		params.Rooms = append(params.Rooms, room.ID)
		roomIndex[room.ID] = i
		if windows != nil {
			params.RoomLimits = append(params.RoomLimits, int64(window.Limit+1))
			params.FreshWindows = append(params.FreshWindows, window.Fresh)
		}
	}
	if len(params.Rooms) == 0 {
		return nil
	}
	return readConversationTimelines(ctx, bound, params, rooms, roomIndex, limit, windows)
}

// readSlidingRooms reads only the windows chosen from this snapshot. A room
// appearing or expanding into a window needs history even before the last pos.
func readSlidingRooms(ctx context.Context, bound *BoundStore, req app.ConversationSyncRead, page *app.ConversationSyncPage, since *string) error {
	if err := readConversationAccountData(ctx, bound, req, page); err != nil {
		return err
	}
	windows := req.SelectRooms(page.Rooms)
	selected := make([]app.ConversationSyncRoom, 0, len(windows))
	var fresh []uuid.UUID
	fullRoster := make(map[uuid.UUID]bool)
	for _, room := range page.Rooms {
		if window, ok := windows[room.ID]; ok {
			selected = append(selected, room)
			if window.Fresh {
				fresh = append(fresh, room.ID)
			}
			if window.FullRoster {
				fullRoster[room.ID] = true
			}
		}
	}
	page.Rooms = selected
	changed, err := readChangedRooms(ctx, bound, page.Rooms, since)
	if err != nil {
		return err
	}
	if err := readSyncTimelines(ctx, bound, req, page.Rooms, since, 0, windows, changed); err != nil {
		return err
	}
	if req.Markers {
		if err := readSyncRoomMarkers(ctx, bound, page.Rooms, since, fresh, changed); err != nil {
			return err
		}
	}
	if len(selected) != 0 {
		req.Lazy = true
		facts, err := readSyncRoomFacts(ctx, bound, page.Rooms, req, fullRoster, nil)
		if err != nil {
			return err
		}
		page.RoomFacts = facts
	}
	return readConversationUnread(ctx, bound, page, page.Rooms, false)
}

// readConversationUnread counts the unread events of rooms, the page's rooms or those it reads again, under the reader's
// push rules (#375). The settings come with the account data when that read took the room tags, else from one keyed read.
func readConversationUnread(ctx context.Context, bound *BoundStore, page *app.ConversationSyncPage, rooms []app.ConversationSyncRoom, byThread bool) error {
	reader, settings := app.ActorFrom(ctx).Effective, page.PushSettings
	if page.MutedRooms == nil {
		all, err := bound.readPushSettings(ctx, []uuid.UUID{reader})
		if err != nil {
			return err
		}
		settings = all[reader]
	}
	counted := make(map[uuid.UUID]unreadRoom, len(rooms))
	index := make(map[uuid.UUID]int, len(rooms))
	var name string
	for i := range rooms {
		rooms[i].Unread = &app.ConversationUnread{}
		// A muted room counts nothing, as a Matrix server counts a room under a dont_notify override rule.
		if !rooms[i].State.IsSpace && !rooms[i].Tags[app.MatrixMutedTag] {
			index[rooms[i].ID], name = i, rooms[i].ViewerName // the reader's display name, the same in every room
			counted[rooms[i].ID] = unreadRoom{oneToOne: rooms[i].Others == 1, conversation: rooms[i].IsConversation,
				mentionsOnly: rooms[i].Tags[app.MatrixMentionsOnlyTag], allMessages: rooms[i].Tags[app.MatrixAllMessagesTag]}
		}
	}
	counts, err := bound.countUnread(ctx, kind.NewPushRules(settings, reader, name), counted, sqlc.NativeSyncUnreadParams{
		Recipient: reader, ByThread: byThread, CallTypes: matrixCallTypes,
	})
	if err != nil {
		return fmt.Errorf("read Matrix unread counts: %w", err)
	}
	for key, count := range counts {
		room := &rooms[index[key[0]]]
		if key[1] == uuid.Nil {
			room.Unread.Notifications += count.Notifications
			room.Unread.Highlights += count.Highlights
			continue
		}
		if room.UnreadThreads == nil {
			room.UnreadThreads = make(map[uuid.UUID]app.ConversationUnread)
		}
		room.UnreadThreads[key[1]] = count.ConversationUnread
	}
	return nil
}

// matrixCallTypes are the call signals a count reads: Matrix VoIP invites and MSC4075 call notifications, which count
// when they ring.
var matrixCallTypes = []string{"m.call.invite", "org.matrix.msc4075.call.notify", "org.matrix.msc4075.rtc.notification"}

// unreadRoom is a room a count reads, as the push rules see it (oneToOne: two joined members, the reader and one other),
// with the reader's notification level of it.
type unreadRoom struct{ oneToOne, conversation, mentionsOnly, allMessages bool }

// unreadCount is a room or thread lane's unread events counted under the reader's push rules, and the rings and call
// invites among its notifications.
type unreadCount struct {
	app.ConversationUnread
	calls int64
}

// countUnread counts the rooms' unread events under the reader's push rules (#375), keyed by room and thread lane (nil
// for the main timeline, and for every event without byThread). The read groups the events by each fact a default
// rule's condition tests; each group is evaluated once, with the sender's power level read for an event that may ask to
// notify the whole room.
func (s *BoundStore) countUnread(ctx context.Context, rules kind.PushRules, rooms map[uuid.UUID]unreadRoom, params sqlc.NativeSyncUnreadParams) (map[[2]uuid.UUID]unreadCount, error) {
	if len(rooms) == 0 {
		return nil, nil
	}
	params.Rooms = slices.Collect(maps.Keys(rooms))
	params.Cores, params.AtRoom = rules.Cores(), kind.AtRoomCore
	rows, err := s.q.NativeSyncUnread(ctx, params)
	if err != nil {
		return nil, err
	}
	notifiers := make(map[uuid.UUID]bool)
	for _, row := range rows {
		if row.Notifier != uuid.Nil {
			notifiers[row.RoomID] = true
		}
	}
	notifies, err := s.roomNotifiers(ctx, notifiers, func(room uuid.UUID) bool { return rooms[room].conversation })
	if err != nil {
		return nil, err
	}
	counts := make(map[[2]uuid.UUID]unreadCount)
	for _, row := range rows {
		event, counted := unreadEvent(row, params.Recipient)
		if !counted {
			continue
		}
		room := rooms[row.RoomID]
		event.OneToOne, event.MentionsOnly, event.AllMessages = room.oneToOne, room.mentionsOnly, room.allMessages
		event.SenderNotifies = notifies[[2]uuid.UUID{row.RoomID, row.Notifier}]
		notifications, highlights := rules.Count(event, row.Events)
		key := [2]uuid.UUID{row.RoomID, row.ThreadRoot}
		count := counts[key]
		count.Notifications += notifications
		count.Highlights += highlights
		if event.Ring || event.CallInvite {
			count.calls += notifications
		}
		counts[key] = count
	}
	return counts, nil
}

// unreadEvent is a counted group's facts, false for a call signal that neither rings nor invites.
func unreadEvent(row sqlc.NativeSyncUnreadRow, reader uuid.UUID) (kind.PushEvent, bool) {
	event := kind.PushEvent{Notice: row.Notice, HasMentions: row.HasMentions, MentionsMe: row.MentionsMe, RoomMention: row.RoomMention,
		Body: row.Body,
		Edit: row.Kind == "replace", Member: row.Kind == "member", Reaction: row.Kind == "reaction"}
	switch {
	case row.Kind != "call_notify":
		return event, true
	case row.CallType == "m.call.invite":
		event.CallInvite = true
		return event, true
	case !app.RTCRings(row.CallType, row.NotifyType, row.NotificationType):
		return event, false
	}
	event.Ring = true
	actors, room, present := storedMentions(row.CallMentions)
	event.HasMentions, event.RoomMention, event.MentionsMe = present, room, slices.Contains(actors, reader)
	return event, true
}

// storedMentions is an event's stored mentions (a message's, or a call signal's m.mentions as sent): the local users they
// name by Matrix user id, their room mention and whether there are any.
func storedMentions(raw json.RawMessage) ([]uuid.UUID, bool, bool) {
	var mentions struct {
		UserIDs []string `json:"user_ids"`
		Room    bool     `json:"room"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &mentions) != nil {
		return nil, false, len(raw) != 0
	}
	actors := make([]uuid.UUID, 0, len(mentions.UserIDs))
	for _, user := range mentions.UserIDs {
		local, _, _ := strings.Cut(strings.TrimPrefix(user, "@"), ":")
		if actor, err := uuid.Parse(local); err == nil && strings.HasPrefix(user, "@") {
			actors = append(actors, actor)
		}
	}
	return actors, mentions.Room, true
}

// roomNotifiers is who may notify each of the rooms as a whole: a member whose power level reaches its notifications.room
// level, 50, which DELETE_MESSAGE gives, and GRANT in a direct or group room (the power levels clients read).
func (s *BoundStore) roomNotifiers(ctx context.Context, rooms map[uuid.UUID]bool, conversation func(uuid.UUID) bool) (map[[2]uuid.UUID]bool, error) {
	if len(rooms) == 0 {
		return nil, nil
	}
	read := make([]NativeRosterRoom, 0, len(rooms))
	for room := range rooms {
		read = append(read, NativeRosterRoom{Room: room, Messaging: conversation(room)})
	}
	holders, err := ReadNativeRosterHolders(ctx, s, read)
	if err != nil {
		return nil, err
	}
	notifies := make(map[[2]uuid.UUID]bool, len(holders))
	for _, holder := range holders {
		if holder.Privilege == "DELETE_MESSAGE" || holder.Privilege == "GRANT" && conversation(holder.Room) {
			notifies[[2]uuid.UUID{holder.Room, holder.Actor}] = true
		}
	}
	return notifies, nil
}

func readSyncRoomMarkers(ctx context.Context, bound *BoundStore, rooms []app.ConversationSyncRoom, since *string, fresh []uuid.UUID,
	changed map[uuid.UUID]bool,
) error {
	ids := make([]uuid.UUID, 0, len(rooms))
	for _, room := range rooms {
		if !room.State.IsSpace && (changed == nil || changed[room.ID] || slices.Contains(fresh, room.ID)) {
			ids = append(ids, room.ID)
		}
	}
	markers, err := bound.readMatrixRoomMarkers(ctx, ids, since, fresh, false, true)
	if err != nil {
		return fmt.Errorf("read sync markers: %w", err)
	}
	for i := range rooms {
		rooms[i].Markers = markers[rooms[i].ID]
	}
	return nil
}

// readChangedRooms lists the rooms with a row the client's position does not show (C1). Timelines and markers are
// read after that position, so the other rooms have none and their reads are skipped. Without a position (nil), every
// room is read.
func readChangedRooms(ctx context.Context, bound *BoundStore, rooms []app.ConversationSyncRoom, since *string) (map[uuid.UUID]bool, error) {
	if since == nil {
		return nil, nil
	}
	ids := make([]uuid.UUID, 0, len(rooms))
	for _, room := range rooms {
		if !room.State.IsSpace {
			ids = append(ids, room.ID)
		}
	}
	return changedRoomIDs(ctx, bound, ids, *since)
}

// changedRoomIDs lists the rooms among ids with a row the snapshot since does not show.
func changedRoomIDs(ctx context.Context, bound *BoundStore, ids []uuid.UUID, since string) (map[uuid.UUID]bool, error) {
	changed := make(map[uuid.UUID]bool)
	if len(ids) == 0 {
		return changed, nil
	}
	rows, err := bound.q.NativeSyncChangedRooms(ctx, sqlc.NativeSyncChangedRoomsParams{Rooms: ids, PreviousSnapshot: since})
	if err != nil {
		return nil, fmt.Errorf("read changed rooms: %w", err)
	}
	for _, id := range rows {
		changed[id] = true
	}
	return changed, nil
}

// readSyncRoomFacts reads the facts of the rooms' state; the presence peers include the joined members the kept direct
// and group rooms had when last read (DeliveredPeers): a membership change writes a member event, so no kept room has
// one since.
func readSyncRoomFacts(ctx context.Context, bound *BoundStore, rooms []app.ConversationSyncRoom,
	req app.ConversationSyncRead, fullRoster map[uuid.UUID]bool, kept []app.ConversationSyncRoom,
) (*app.SyncRoomFacts, error) {
	viewer := app.VerdictActor(ctx)
	q := syncRosterQuery(viewer, rooms, req.Lazy, req.DeliveredMembers, fullRoster)
	worldReadable := make(map[uuid.UUID]bool, len(q.RoomIDs))
	var rosters []app.RoomMembership
	var err error
	if len(q.RoomIDs) > 0 { // a read that keeps every room reads no roster
		if rosters, err = readNativeRoster(ctx, bound, q, worldReadable); err != nil {
			return nil, err
		}
	}
	facts := &app.SyncRoomFacts{Members: make(map[uuid.UUID]app.RoomMembership, len(rosters)), WorldReadable: worldReadable,
		Joined: joinedPeers(rosters)}
	if req.PresenceWait > 0 {
		for _, room := range kept {
			facts.Joined[room.ID] = req.DeliveredPeers[room.ID]
		}
		facts.Presence, err = readMatrixPresence(ctx, bound.q, facts.PresencePeers(app.VerdictActor(ctx)),
			bound.deployment.Matrix.Session.DeviceIdle, req.PresenceWait)
		if err != nil {
			return nil, err
		}
	}
	actors := make(map[uuid.UUID]struct{})
	for _, r := range app.ProjectNativeMemberships(rosters, q) {
		facts.Members[r.RoomID] = r
		for _, member := range r.Members {
			actors[member.ActorID] = struct{}{}
		}
	}
	ids := make([]uuid.UUID, 0, len(actors))
	for id := range actors {
		ids = append(ids, id)
	}
	facts.Profiles, err = bound.NativeSyncProfiles().Profiles(ctx, viewer, ids)
	if err != nil {
		return nil, err
	}
	if bound.matrixCalls && len(q.RoomIDs) > 0 {
		facts.CallStates, err = bound.CallRoomStates(ctx, q.RoomIDs)
	}
	return facts, err
}

func syncRosterQuery(viewer uuid.UUID, rooms []app.ConversationSyncRoom, lazy bool,
	delivered map[uuid.UUID][]uuid.UUID, fullRoster map[uuid.UUID]bool,
) app.RoomMembershipQuery {
	q := app.RoomMembershipQuery{ActorID: viewer, Lazy: lazy, FullRosterRooms: fullRoster,
		TimelineSenders: make(map[uuid.UUID][]uuid.UUID), DeliveredMembers: delivered}
	for _, room := range rooms {
		q.RoomIDs = append(q.RoomIDs, room.ID)
		if q.LazyRoom(room.ID) {
			for _, event := range room.Timeline {
				if event.SenderID != nil {
					q.TimelineSenders[room.ID] = append(q.TimelineSenders[room.ID], *event.SenderID)
				}
			}
			for _, hero := range room.Heroes {
				q.TimelineSenders[room.ID] = append(q.TimelineSenders[room.ID], hero.ActorID)
			}
		}
	}
	return q
}

// readPageRooms reads the page's rooms, which the waiter then watches: for a KeepDelivered read only the changed ones
// (Reread), otherwise every room the request scopes.
func readPageRooms(ctx context.Context, bound *BoundStore, req app.ConversationSyncRead, previous *string,
) (rooms []app.ConversationSyncRoom, reread map[uuid.UUID]bool, err error) {
	if req.KeepDelivered && previous != nil && req.Room == nil && req.ConversationRooms != nil {
		rooms, reread, err = readDeltaRooms(ctx, bound, req, *previous)
	} else {
		rooms, err = readConversationSyncRooms(ctx, bound, req)
	}
	if err == nil && req.WatchRooms != nil {
		req.WatchRooms(rooms)
	}
	return rooms, reread, err
}

// readDeltaRooms reads the state of the reader's direct and group rooms that a row or a change mark after its position
// touched or that the position was not served (with presence, also those served without their peers), and of the rooms
// the request names. It keeps the other direct and group rooms as delivered: a write that changes what a sync shows of
// one leaves a row or marks it (MarkRoomChanges, #325).
func readDeltaRooms(ctx context.Context, bound *BoundStore, req app.ConversationSyncRead, since string,
) ([]app.ConversationSyncRoom, map[uuid.UUID]bool, error) {
	scope, err := bound.q.NativeSyncConversationScope(ctx, since)
	if err != nil {
		return nil, nil, fmt.Errorf("read conversation scope: %w", err)
	}
	ids := make([]uuid.UUID, 0, len(scope))
	for _, room := range scope {
		ids = append(ids, room.RoomID)
	}
	changed, err := changedRoomIDs(ctx, bound, ids, since)
	if err != nil {
		return nil, nil, err
	}
	viewer := app.VerdictActor(ctx)
	read := slices.Clone(req.ConversationRooms)
	var kept []app.ConversationSyncRoom
	for _, room := range scope {
		_, served := req.DeliveredMembers[room.RoomID]
		switch {
		case slices.Contains(req.ConversationRooms, room.RoomID): // named, so read already
		case !served || room.Marked || changed[room.RoomID] || (req.PresenceWait > 0 && req.DeliveredPeers[room.RoomID] == nil):
			read = append(read, room.RoomID)
		default:
			kept = append(kept, app.ConversationSyncRoom{ID: room.RoomID, IsConversation: true, DirectPeer: directPeer(room.PairKey, viewer)})
		}
	}
	rooms := make([]app.ConversationSyncRoom, 0, len(read)+len(kept))
	if len(read) > 0 {
		fresh, err := readSyncRooms(ctx, bound, app.ProjectionQuery{ActorID: viewer, IDs: read}, false)
		if err != nil {
			return nil, nil, err
		}
		rooms = append(rooms, fresh...)
	}
	reread := make(map[uuid.UUID]bool, len(rooms))
	for _, room := range rooms {
		reread[room.ID] = true
	}
	return append(rooms, kept...), reread, nil
}

// directPeer is the other actor of a direct room's pair key, the reader itself in a direct room with itself.
func directPeer(pairKey string, viewer uuid.UUID) uuid.UUID {
	first, second, ok := strings.Cut(pairKey, ":")
	a, errA := uuid.Parse(first)
	b, errB := uuid.Parse(second)
	switch {
	case !ok || errA != nil || errB != nil:
		return uuid.Nil
	case a == viewer:
		return b
	case b == viewer:
		return a
	}
	return uuid.Nil
}

func readConversationSyncRooms(ctx context.Context, bound *BoundStore, req app.ConversationSyncRead) ([]app.ConversationSyncRoom, error) {
	if req.Room != nil {
		err := readableTimelineRoom(ctx, bound, *req.Room)
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []app.ConversationSyncRoom{{ID: *req.Room}}, nil
	}
	return readSyncRooms(ctx, bound, app.ProjectionQuery{ActorID: app.VerdictActor(ctx), ConversationRooms: req.ConversationRooms},
		req.SelectRooms != nil)
}

// readSyncRooms reads the joined rooms the query projects, with their summaries.
func readSyncRooms(ctx context.Context, bound *BoundStore, query app.ProjectionQuery, sliding bool) ([]app.ConversationSyncRoom, error) {
	nodes, err := bound.ProjectedNodes(ctx, query)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(nodes))
	for _, node := range nodes {
		if node.Joined {
			ids = append(ids, node.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	states := app.ProjectedRoomStates(nodes, ids)
	summaries, err := bound.q.NativeSyncConversationRooms(ctx, sqlc.NativeSyncConversationRoomsParams{JoinedIds: ids, Sliding: sliding})
	if err != nil {
		return nil, fmt.Errorf("read conversation summaries: %w", err)
	}
	out := make([]app.ConversationSyncRoom, 0, len(ids))
	for _, summary := range summaries {
		if len(out) == 0 || out[len(out)-1].ID != summary.ID {
			out = append(out, app.ConversationSyncRoom{
				ID: summary.ID, DirectPeer: directPeer(summary.PairKey, query.ActorID), IsConversation: summary.IsConversation, State: states[summary.ID],
				ViewerName: summary.ViewerName, Others: summary.Others, Activity: summary.Activity,
			})
		}
		if summary.HeroActor != uuid.Nil {
			room := &out[len(out)-1]
			room.Heroes = append(room.Heroes, app.ConversationHero{ActorID: summary.HeroActor, DisplayName: summary.HeroName})
		}
	}
	return out, nil
}

func readConversationTimelines(ctx context.Context, bound *BoundStore, params sqlc.NativeSyncConversationTimelineParams,
	rooms []app.ConversationSyncRoom, roomIndex map[uuid.UUID]int, limit int, windows map[uuid.UUID]app.ConversationSyncWindow) error {
	rows, err := bound.q.NativeSyncConversationTimeline(ctx, params)
	if err != nil {
		return fmt.Errorf("read conversation timeline: %w", err)
	}
	for _, row := range rows {
		room := &rooms[roomIndex[row.ScopeID]]
		if len(room.Timeline) == max(limit, windows[room.ID].Limit) {
			room.Limited = true
			continue
		}
		room.Timeline = append(room.Timeline, conversationRecord(ctx, row))
		if row.Live {
			room.NumLive++
		}
	}
	batches := make([][]app.MessageRecord, 0, len(rooms))
	for _, room := range rooms {
		batches = append(batches, room.Timeline)
	}
	if err := attachJoinFaces(ctx, bound, batches...); err != nil {
		return err
	}
	return bundleConversationRecords(ctx, bound, params.Rooms, batches...)
}

func readConversationLeaves(ctx context.Context, bound *BoundStore, req app.ConversationSyncRead, previous *string) ([]app.MessageRecord, error) {
	if req.Room != nil || previous == nil {
		return nil, nil
	}
	rows, err := bound.q.NativeSyncConversationLeaves(ctx, sqlc.NativeSyncConversationLeavesParams{
		Served: slices.Collect(maps.Keys(req.DeliveredMembers)), PreviousSnapshot: *previous,
	})
	if err != nil {
		return nil, fmt.Errorf("read conversation leaves: %w", err)
	}
	leaves := make([]app.MessageRecord, 0, len(rows))
	for _, row := range rows {
		leaves = append(leaves, app.MessageRecord{
			ID: row.ID, ScopeID: row.ScopeID, Kind: "member", SenderID: row.SenderID,
			OriginServerTS: time.UnixMilli(row.OriginServerTs), StateKey: row.StateKey, Payload: row.Payload,
		})
	}
	return leaves, nil
}

func conversationRecord(ctx context.Context, row sqlc.NativeSyncConversationTimelineRow) app.MessageRecord {
	record := app.MessageRecord{
		ID: row.ID, ScopeID: row.ScopeID, OriginServerTS: time.UnixMilli(row.OriginServerTs),
		Kind: row.Kind, SenderID: row.SenderID, StateKey: row.StateKey, RelationID: row.RelationID, ReplyRootID: row.ReplyRootID,
		Payload: row.Payload, Redacted: row.Redacted,
	}
	record.TransactionID = ownTransaction(ctx, record, row.TransactionID, row.RetryKey)
	if row.RelationKind != nil {
		record.RelationKind = *row.RelationKind
	}
	if row.FileID != uuid.Nil && row.LocatorID != uuid.Nil {
		record.Media = &app.MessageFileView{FileID: row.FileID, LocatorID: row.LocatorID,
			DisplayName: row.Name, MimeType: row.Mime, Size: row.Size, ContentMetadata: row.ContentMetadata}
	}
	return record
}
