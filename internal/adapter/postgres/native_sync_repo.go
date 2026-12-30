package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func (s *Store) ReadMatrixPreferences(ctx context.Context) (map[string]json.RawMessage, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[string]json.RawMessage, error) {
		var page app.ConversationSyncPage
		err := bound.readMatrixAccountData(ctx, &page, sqlc.NativeMatrixPreferencesParams{Preferences: true})
		return page.Preferences, err
	})
}

func (s *Store) ReadMatrixMutedRooms(ctx context.Context) ([]uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]uuid.UUID, error) {
		var page app.ConversationSyncPage
		err := bound.readMatrixAccountData(ctx, &page, sqlc.NativeMatrixPreferencesParams{GlobalTags: true})
		return page.MutedRooms, err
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
		page.MutedRooms = []uuid.UUID{}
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
	if i, joined := indices[*row.Room]; joined {
		room := &page.Rooms[i]
		room.TagData = row.Value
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
		if err := bound.setMatrixPreference(ctx, name, stateKey, value); err != nil || name != "chat_presence" {
			return err
		}
		// Showing or hiding presence changes what peers see, so their waiting syncs re-read it now.
		return bound.q.NotifyMatrixPresence(ctx)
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
		var err error
		page.Rooms, err = readConversationSyncRooms(ctx, bound, req)
		if err != nil {
			return err
		}
		if req.WatchRooms != nil {
			req.WatchRooms(page.Rooms)
		}
		var previous *string
		if page.Next.SameCluster(req.Since) {
			previous = &req.Since.Snapshot
		} else if req.After != nil && req.Since != nil {
			return domain.ErrInvalid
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
	changed, err := readChangedRooms(ctx, bound, page.Rooms, since)
	if err != nil {
		return err
	}
	if err := readSyncTimelines(ctx, bound, req, page.Rooms, since, limit, nil, changed); err != nil {
		return err
	}
	if req.Markers {
		if err := readSyncRoomMarkers(ctx, bound, page.Rooms, since, nil, changed); err != nil {
			return err
		}
	}
	if req.Unread {
		if err := readConversationUnread(ctx, bound, page.Rooms, req.ThreadUnread); err != nil {
			return err
		}
	}
	if req.Roster || req.PresenceWait > 0 {
		page.RoomFacts, err = readSyncRoomFacts(ctx, bound, page.Rooms, req, nil)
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
	if err := readSlidingRoomDetails(ctx, bound, selected, page.Rooms); err != nil {
		return err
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
		facts, err := readSyncRoomFacts(ctx, bound, page.Rooms, req, fullRoster)
		if err != nil {
			return err
		}
		page.RoomFacts = facts
	}
	return readConversationUnread(ctx, bound, page.Rooms, false)
}

func readConversationUnread(ctx context.Context, bound *BoundStore, rooms []app.ConversationSyncRoom, byThread bool) error {
	ids := make([]uuid.UUID, 0, len(rooms))
	index := make(map[uuid.UUID]int, len(rooms))
	for i := range rooms {
		rooms[i].Unread = &app.ConversationUnread{}
		// A muted room counts nothing, as a Matrix server counts a room under a dont_notify override rule.
		if !rooms[i].State.IsSpace && !rooms[i].Tags[app.MatrixMutedTag] {
			index[rooms[i].ID] = i
			ids = append(ids, rooms[i].ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	const (
		callInvite      = "m.call.invite"
		callNotify      = "org.matrix.msc4075.call.notify"
		rtcNotification = "org.matrix.msc4075.rtc.notification"
	)
	rows, err := bound.q.NativeSyncUnread(ctx, sqlc.NativeSyncUnreadParams{
		Rooms: ids, ByThread: byThread, Recipient: app.ActorFrom(ctx).Effective,
		CallTypes: []string{callInvite, callNotify, rtcNotification},
	})
	if err != nil {
		return fmt.Errorf("read Matrix unread counts: %w", err)
	}
	for _, row := range rows {
		// Like Synapse's .m.rule.call, an incoming ring notifies without a highlight.
		if row.CallType == callNotify && row.NotifyType != "ring" ||
			row.CallType == rtcNotification && row.NotificationType != "ring" {
			continue
		}
		room := &rooms[index[row.RoomID]]
		count := app.ConversationUnread{Notifications: row.Notifications, Highlights: row.Highlights}
		if row.ThreadRoot == uuid.Nil {
			room.Unread.Notifications += count.Notifications
			room.Unread.Highlights += count.Highlights
		} else {
			if room.UnreadThreads == nil {
				room.UnreadThreads = make(map[uuid.UUID]app.ConversationUnread)
			}
			room.UnreadThreads[row.ThreadRoot] = count
		}
	}
	return nil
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
	changed := make(map[uuid.UUID]bool)
	if len(ids) == 0 {
		return changed, nil
	}
	rows, err := bound.q.NativeSyncChangedRooms(ctx, sqlc.NativeSyncChangedRoomsParams{Rooms: ids, PreviousSnapshot: *since})
	if err != nil {
		return nil, fmt.Errorf("read changed rooms: %w", err)
	}
	for _, id := range rows {
		changed[id] = true
	}
	return changed, nil
}

func readSyncRoomFacts(ctx context.Context, bound *BoundStore, rooms []app.ConversationSyncRoom,
	req app.ConversationSyncRead, fullRoster map[uuid.UUID]bool,
) (*app.SyncRoomFacts, error) {
	viewer := app.VerdictActor(ctx)
	q := syncRosterQuery(viewer, rooms, req.Lazy, req.DeliveredMembers, fullRoster)
	worldReadable := make(map[uuid.UUID]bool, len(q.RoomIDs))
	rosters, err := readNativeRoster(ctx, bound, q, worldReadable)
	if err != nil {
		return nil, err
	}
	facts := &app.SyncRoomFacts{Members: make(map[uuid.UUID]app.RoomMembership, len(rosters)), WorldReadable: worldReadable,
		Joined: joinedPeers(rosters)}
	if req.PresenceWait > 0 {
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
	if bound.matrixCalls {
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
	if req.SelectRooms != nil {
		return readSlidingListRooms(ctx, bound, req)
	}
	nodes, err := bound.ProjectedNodes(ctx, app.ProjectionQuery{
		ActorID: app.VerdictActor(ctx), ConversationRooms: req.ConversationRooms,
	})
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
	summaries, err := bound.q.NativeSyncConversationRooms(ctx, sqlc.NativeSyncConversationRoomsParams{JoinedIds: ids})
	if err != nil {
		return nil, fmt.Errorf("read conversation summaries: %w", err)
	}
	out := make([]app.ConversationSyncRoom, 0, len(ids))
	for _, summary := range summaries {
		if len(out) == 0 || out[len(out)-1].ID != summary.ID {
			out = append(out, app.ConversationSyncRoom{
				ID: summary.ID, DirectPeer: summary.DirectPeer, IsConversation: summary.IsConversation, State: states[summary.ID],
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

// readSlidingListRooms reads what the sliding lists filter, order and count: every eligible room, with only its
// eligibility, room type, direct peer and activity. readSlidingRoomDetails reads the rest for the rooms selected.
func readSlidingListRooms(ctx context.Context, bound *BoundStore, req app.ConversationSyncRead) ([]app.ConversationSyncRoom, error) {
	if actor := app.VerdictActor(ctx); actor == uuid.Nil || actor == entity.AnonymousActorID {
		return nil, domain.ErrForbidden
	}
	rows, err := bound.q.NativeSyncListRooms(ctx, sqlc.NativeSyncListRoomsParams{
		Requested: req.ConversationRooms, SpaceTypes: bound.registry.matrixSpaceTypes,
	})
	if err != nil {
		return nil, fmt.Errorf("read sliding list rooms: %w", mapErr(err))
	}
	if len(rows) == 0 {
		return nil, nil
	}
	rooms := make([]app.ConversationSyncRoom, len(rows))
	for i, row := range rows {
		rooms[i] = app.ConversationSyncRoom{ID: row.ID, IsConversation: row.IsConversation, DirectPeer: row.DirectPeer,
			Activity: row.Activity, State: app.RoomComputedState{IsSpace: row.IsSpace}}
	}
	return rooms, nil
}

// readSlidingRoomDetails reads the selected rooms' computed state and summary. A room's m.space.child edges name the
// eligible rooms it is the collapsed parent of. A conversation sits under the messaging umbrella below no Matrix space,
// so it is nobody's child: the graph is the selected rooms and the other eligible (named, subscribed or held) rooms.
func readSlidingRoomDetails(ctx context.Context, bound *BoundStore, selected, eligible []app.ConversationSyncRoom) error {
	if len(selected) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(selected))
	index := make(map[uuid.UUID]int, len(selected))
	for i, room := range selected {
		ids[i], index[room.ID] = room.ID, i
	}
	graph := slices.Clone(ids)
	for _, room := range eligible {
		if !room.IsConversation {
			graph = append(graph, room.ID)
		}
	}
	slices.SortFunc(graph, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	nodes, err := bound.ProjectedNodes(ctx, app.ProjectionQuery{ActorID: app.VerdictActor(ctx), IDs: slices.Compact(graph)})
	if err != nil {
		return err
	}
	states := app.ProjectedRoomStates(nodes, ids)
	summaries, err := bound.q.NativeSyncConversationRooms(ctx, sqlc.NativeSyncConversationRoomsParams{JoinedIds: ids, Sliding: true})
	if err != nil {
		return fmt.Errorf("read conversation summaries: %w", err)
	}
	read := make(map[uuid.UUID]bool, len(selected))
	for _, summary := range summaries {
		room := &selected[index[summary.ID]]
		if !read[summary.ID] {
			read[summary.ID] = true
			room.State, room.ViewerName, room.Others = states[summary.ID], summary.ViewerName, summary.Others
		}
		if summary.HeroActor != uuid.Nil {
			room.Heroes = append(room.Heroes, app.ConversationHero{ActorID: summary.HeroActor, DisplayName: summary.HeroName})
		}
	}
	return nil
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
