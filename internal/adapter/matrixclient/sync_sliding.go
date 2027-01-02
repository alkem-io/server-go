package matrixclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

const (
	slidingSyncPath = "/unstable/org.matrix.simplified_msc3575/sync"
	slidingPosition = "sliding"
)

type slidingRoomConfig struct {
	TimelineLimit int        `json:"timeline_limit"`
	RequiredState [][]string `json:"required_state"`
	digest        string     // what the delivery record keeps of a selected room's rendering (choose, #22)
}

type slidingList struct {
	slidingRoomConfig
	Ranges  [][]int `json:"ranges"`
	Filters struct {
		DM           *bool     `json:"is_dm"`
		Invite       *bool     `json:"is_invite"`
		RoomTypes    []*string `json:"room_types"`
		NotRoomTypes []*string `json:"not_room_types"`
		Tags         []string  `json:"tags"`
		NotTags      []string  `json:"not_tags"`
	} `json:"filters"`
}

type slidingExtension struct {
	Enabled bool     `json:"enabled"`
	Rooms   []string `json:"rooms"`
	Lists   []string `json:"lists"`
}

type slidingRequest struct {
	SetPresence       *string                      `json:"set_presence"`
	ConnID            syncConnection               `json:"conn_id"`
	Lists             map[string]slidingList       `json:"lists"`
	RoomSubscriptions map[string]slidingRoomConfig `json:"room_subscriptions"`
	Extensions        map[string]slidingExtension  `json:"extensions"`
	Rooms             []string                     `json:"io.alkemio.rooms"`
}

type slidingRoutes struct {
	conversationRoutes
	typing app.SyncTyping
}

// Sliding serves the pinned Web Labs and Element X MSC4186 request and response.
func (s *SyncRoutes) Sliding(r chi.Router, reader ConversationReader, wakes app.StreamWakes, typing app.SyncTyping) {
	sliding := slidingRoutes{conversationRoutes: conversationRoutes{SyncRoutes: s, reader: reader, wakes: wakes}, typing: typing}
	r.Post(slidingSyncPath, sliding.sync)
	r.Post(syncStreamPath, sliding.stream)
	r.Put(syncStreamPath+"/{connID}", sliding.change)
}

// parse reads a sliding request body, POST sliding sync's and the stream's alike (#22).
func (s *slidingRoutes) parse(w http.ResponseWriter, r *http.Request) (Session, *slidingSelection, string, bool) {
	sess, ok := s.session(w, r)
	if !ok {
		return sess, nil, "", false
	}
	raw, err := readSendBody(w, r, s.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return sess, nil, "", false
	}
	var wire *slidingRequest
	if err := json.Unmarshal(raw, &wire); err != nil || wire == nil {
		WriteError(w, BadJSON("invalid sliding sync request"))
		return sess, nil, "", false
	}
	mode, err := syncPresenceMode(r.URL.Query(), wire.SetPresence)
	if err == nil {
		var selection *slidingSelection
		if selection, err = wire.request(s.IDs); err == nil {
			return sess, selection, mode, true
		}
	}
	WriteError(w, err)
	return sess, nil, "", false
}

func (s *slidingRoutes) sync(w http.ResponseWriter, r *http.Request) {
	sess, body, mode, ok := s.parse(w, r)
	if !ok {
		return
	}
	wait, err := s.syncWait(r.URL.Query())
	if err != nil {
		WriteError(w, err)
		return
	}
	page, err := s.read(r.Context(), sess, body, mode, r.URL.Query().Get("pos"), wait)
	if err != nil {
		if r.Context().Err() == nil {
			s.fail(w, "sliding sync", err)
		}
		return
	}
	WriteJSON(w, http.StatusOK, page)
}

func (r slidingRequest) request(ids MatrixIDs) (*slidingSelection, error) {
	if len(r.Lists) > 100 || len(r.ConnID) > 16 {
		return nil, InvalidParam("too many lists or invalid conn_id")
	}
	request := &slidingSelection{request: r, lists: make(map[string]app.SyncListRequest), subscriptions: make(map[uuid.UUID]slidingRoomConfig)}
	for name, list := range r.Lists {
		if len(name) > 64 {
			return nil, InvalidParam("list name is too long")
		}
		if err := list.validate(); err != nil {
			return nil, err
		}
		f := list.Filters
		entry := app.SyncListRequest{Filters: app.SyncListFilters{IsDM: f.DM, IsInvite: f.Invite,
			RoomTypes: f.RoomTypes, NotRoomTypes: f.NotRoomTypes, Tags: f.Tags, NotTags: f.NotTags}}
		for _, rg := range list.Ranges {
			if len(rg) != 2 || rg[0] < 0 || rg[1] < rg[0] {
				return nil, InvalidParam("ranges must contain ordered nonnegative pairs")
			}
			entry.Ranges = append(entry.Ranges, [2]int{rg[0], rg[1]})
		}
		request.lists[name] = entry
	}
	named, scope, err := syncRoomScope(ids, r.Rooms)
	if err != nil {
		return nil, err
	}
	request.named, request.roomScope = named, scope
	for wire, cfg := range r.RoomSubscriptions {
		if err := cfg.validate(); err != nil {
			return nil, err
		}
		if id, err := ids.ParseRoom(wire); err == nil {
			request.subscriptions[id] = cfg
		}
	}
	return request, nil
}

func (c slidingRoomConfig) validate() error {
	if c.TimelineLimit < 0 || c.TimelineLimit > 1000 {
		return InvalidParam("timeline_limit")
	}
	for _, pair := range c.RequiredState {
		if len(pair) != 2 || pair[0] == "" {
			return InvalidParam("required_state must contain [type,state_key] pairs")
		}
		if (pair[1] == "$ME" || pair[1] == "$LAZY") && pair[0] != "m.room.member" {
			return InvalidParam("$ME and $LAZY select member state")
		}
	}
	return nil
}

type slidingSelection struct {
	request               slidingRequest
	lists                 map[string]app.SyncListRequest
	subscriptions         map[uuid.UUID]slidingRoomConfig
	named                 []uuid.UUID // sorted; with the subscriptions, the rooms added to the reader's chats
	roomScope             string      // the named rooms' hash the position keeps
	eligible              map[uuid.UUID]bool
	eligibleConversations []app.ConversationSyncRoom
	selected              map[uuid.UUID]slidingRoomConfig
	windows               map[string]app.SyncListWindow
	sticky                bool // a stream's: the connection keeps its subscriptions, so a held room it did not select is dropped
}

func (s *slidingSelection) choose(rooms []app.ConversationSyncRoom, delivery *syncDelivery, ids MatrixIDs) map[uuid.UUID]app.ConversationSyncWindow {
	s.eligible = make(map[uuid.UUID]bool, len(rooms))
	s.eligibleConversations = rooms
	list := make([]app.SyncListRoom, 0, len(rooms))
	for _, room := range rooms {
		s.eligible[room.ID] = true
		// A room read only because this connection holds it stays deliverable but out of the lists.
		_, held := delivery.old[room.ID]
		_, subscribed := s.subscriptions[room.ID]
		_, named := slices.BinarySearchFunc(s.named, room.ID, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		if !held || room.IsConversation || subscribed || named {
			list = append(list, app.SyncListRoom{ID: room.ID, Activity: room.Activity, Space: room.State.IsSpace, DM: room.DirectPeer != uuid.Nil, Tags: room.Tags})
		}
	}
	s.windows = app.SyncListWindows(list, s.lists)
	s.selected = make(map[uuid.UUID]slidingRoomConfig)
	for name, window := range s.windows {
		for _, id := range window.IDs {
			s.add(id, s.request.Lists[name].slidingRoomConfig)
		}
	}
	for room, cfg := range s.subscriptions {
		if s.eligible[room] {
			s.add(room, cfg)
		}
	}
	account, typing := s.request.Extensions["account_data"], s.request.Extensions["typing"]
	out := make(map[uuid.UUID]app.ConversationSyncWindow, len(s.selected))
	for room, cfg := range s.selected {
		prior, delivered := delivery.rooms[room]
		limit := (app.ConversationSyncRead{Limit: cfg.TimelineLimit}).TimelineLimit()
		cfg.digest = cfg.digestOf(limit, account.Enabled && s.includes(account, room, ids), typing.Enabled && s.includes(typing, room, ids))
		s.selected[room] = cfg
		out[room] = app.ConversationSyncWindow{Limit: limit, Fresh: !delivered || limit > prior.TimelineDepth, FullRoster: cfg.fullRoster(),
			Keep: delivered && prior.Config == cfg.digest}
	}
	return out
}

// digestOf names what a room's rendering takes from its config besides the room's data: the timeline limit, the state
// it selects and whether the account data and typing extensions include it. A kept room stays kept while it is the
// digest the room was delivered with (#22); equal digests also mean an equal limit, so a window that keeps a room is
// never Fresh.
func (c slidingRoomConfig) digestOf(limit int, account, typing bool) string {
	state := slices.Clone(c.RequiredState)
	slices.SortFunc(state, slices.Compare[[]string])
	raw, _ := json.Marshal([]any{limit, slices.CompactFunc(state, slices.Equal[[]string]), account, typing}) // plain values always encode
	sum := sha256.Sum256(raw)
	return b64.EncodeToString(sum[:12])
}

func (s *slidingSelection) add(id uuid.UUID, cfg slidingRoomConfig) {
	selected := s.selected[id]
	selected.TimelineLimit = max(selected.TimelineLimit, cfg.TimelineLimit)
	selected.RequiredState = append(selected.RequiredState, cfg.RequiredState...)
	s.selected[id] = selected
}

func (c slidingRoomConfig) fullRoster() bool {
	for _, pair := range c.RequiredState {
		if pair[0] == "m.room.member" && pair[1] != "$LAZY" && pair[1] != "$ME" {
			return true
		}
	}
	return slices.ContainsFunc(c.RequiredState, func(pair []string) bool { return pair[0] == "*" && pair[1] == "*" }) &&
		!slices.ContainsFunc(c.RequiredState, func(pair []string) bool { return pair[0] == "m.room.member" && pair[1] == "$LAZY" })
}

// slidingPoll is one sliding read's state: its request, selection and delivery record at its position, and the page it
// read last with what that page rendered.
type slidingPoll struct {
	req               app.ConversationSyncRead
	selection         *slidingSelection
	delivery          *syncDelivery
	prior             conversationCursor
	page              app.ConversationSyncPage
	rooms, extensions map[string]any
	changed           bool
}

// read answers one sliding batch after the position token, waiting up to wait for news. It knows no transport: a POST
// passes its query's pos and timeout; the stream runs the same prepare and poll (#22).
func (s *slidingRoutes) read(ctx context.Context, sess Session, selection *slidingSelection, mode, token string, wait time.Duration,
) (map[string]any, error) {
	p, err := s.prepare(ctx, sess, selection, mode, token, nil)
	if err == nil {
		err = s.pollSliding(ctx, sess, p, wait, nil)
	}
	if err != nil {
		return nil, err
	}
	return s.respond(ctx, sess, p.page, p.selection, p.delivery, p.prior, p.rooms, p.extensions)
}

// prepare opens a read at the position token: the delivery record it continues, the selection and the request.
func (s *slidingRoutes) prepare(ctx context.Context, sess Session, selection *slidingSelection, mode, token string, stream *syncStream,
) (*slidingPoll, error) {
	var cursor conversationCursor
	if token != "" && (s.Tokens.open(token, slidingPosition, &cursor) != nil || cursor.Snapshot == "" || cursor.Delivery == uuid.Nil) {
		return nil, unknownSlidingPosition()
	}
	if cursor.RoomScope != selection.roomScope {
		// A changed room set restarts the connection, as classic does. The client keeps the presence it was sent.
		cursor, token = conversationCursor{PresenceAcks: cursor.PresenceAcks}, ""
	}
	delivery, err := startSyncDelivery(ctx, s.Deliveries, cursor, sess.DeviceID, slidingPosition, selection.request.ConnID)
	if err != nil {
		return nil, err
	}
	delivery.presence = mode
	if selection, err = stream.adopt(delivery, selection, s.IDs); err != nil {
		return nil, err
	}
	// The read also covers the rooms this connection already holds, so a dropped subscription is not taken for lost access.
	rooms := append(make([]uuid.UUID, 0, len(selection.named)+len(selection.subscriptions)+len(delivery.old)), selection.named...)
	rooms = slices.AppendSeq(slices.AppendSeq(rooms, maps.Keys(selection.subscriptions)), maps.Keys(delivery.old))
	req := app.ConversationSyncRead{
		RoomTags: s.RoomTags != nil,
		Roster:   true, Lazy: true, Markers: selection.request.Extensions["receipts"].Enabled || selection.request.Extensions["account_data"].Enabled,
		Preferences: selection.request.Extensions["account_data"].Enabled, DeliveredMembers: delivery.deliveredMembers(s.IDs),
		ConversationRooms: rooms,
		SelectRooms: func(rooms []app.ConversationSyncRoom) map[uuid.UUID]app.ConversationSyncWindow {
			return selection.choose(rooms, delivery, s.IDs)
		},
		// A continuing read keeps the direct and group rooms unchanged since its position, as classic does (#22).
		KeepDelivered: true, DeliveredPeers: delivery.peers,
	}
	req.SnapshotOnly = len(selection.lists) == 0 && len(selection.subscriptions) == 0 && len(delivery.old) == 0 && !req.Preferences
	stream.watchOwnRooms(&req)
	if token != "" {
		if !delivery.resumed {
			return nil, unknownSlidingPosition()
		}
		req.Since = &cursor.ConversationSnapshot
	}
	return &slidingPoll{req: req, selection: selection, delivery: delivery, prior: cursor}, nil
}

func unknownSlidingPosition() *Error {
	return &Error{Status: http.StatusBadRequest, Code: "M_UNKNOWN_POS", Message: "unknown position"}
}

// otherClusterPosition is a position of another database cluster or timeline, which the stream resets as "cluster".
var otherClusterPosition = &Error{Status: http.StatusBadRequest, Code: "M_UNKNOWN_POS", Message: "position from another cluster"}

// pollSliding waits in the shared loop until a step finds news. A stream stays in it for its life: before every step
// after its opening it checks its admission and its record, and each step delivers its own batch (#22).
func (s *slidingRoutes) pollSliding(ctx context.Context, sess Session, p *slidingPoll, wait time.Duration, stream *syncStream) error {
	opening := true
	return s.pollSync(ctx, sess.ActorID, &p.req, wait, stream, func(ctx context.Context, reread, final bool) (bool, time.Time, error) {
		if stream != nil && !opening {
			moved, err := stream.recheck(ctx, s, sess, p)
			if err != nil {
				return false, time.Time{}, err
			}
			reread = reread || moved
		}
		opening = false
		typistsUntil, err := s.step(ctx, sess, p, reread)
		if stream == nil || err != nil {
			return p.changed, typistsUntil, err
		}
		return false, typistsUntil, stream.deliver(ctx, s, sess, p, final)
	})
}

// step reads the position's news, from the database again when reread and otherwise only the typists, and renders it. A
// typing-only wake renders the snapshot already read with the current typists.
func (s *slidingRoutes) step(ctx context.Context, sess Session, p *slidingPoll, reread bool) (typistsUntil time.Time, err error) {
	if reread {
		if p.page, err = s.reader.ReadConversationSync(ctx, p.req); err != nil {
			return typistsUntil, err
		}
		if p.req.Since != nil && !p.page.Next.SameCluster(p.req.Since) {
			return typistsUntil, otherClusterPosition
		}
	}
	p.delivery.next.Rooms = p.delivery.next.Rooms[:0]
	p.rooms, p.extensions, typistsUntil, p.changed, err = s.render(ctx, sess, p.page, p.selection, p.delivery, p.prior.AccountAcks)
	return typistsUntil, err
}

// render also names the earliest expiry among the typists it shows, when the wait ends to drop that typist.
func (s *slidingRoutes) render(ctx context.Context, sess Session, page app.ConversationSyncPage,
	selection *slidingSelection, delivery *syncDelivery, priorAccount string,
) (rooms, extensions map[string]any, typistsUntil time.Time, changed bool, err error) {
	global, _, err := s.globalSince(sess, page, selection, priorAccount)
	if err != nil {
		return nil, nil, typistsUntil, false, err
	}
	typists, typistsUntil, err := s.slidingTyping(ctx, page.Rooms, selection)
	if err != nil {
		return nil, nil, typistsUntil, false, err
	}
	aux := slidingAuxiliary{typing: make(map[string]any), account: make(map[string][]any)}
	rooms = make(map[string]any, len(page.Rooms))
	for _, room := range page.Rooms {
		if page.Reread != nil && !page.Reread[room.ID] { // kept as delivered: only its typists can have changed (#22)
			if typing := delivery.carry(room.ID, typists[room.ID]); typing != nil {
				aux.take(s.IDs.Room(room.ID), app.SyncStateEvent{Type: typingEventType, Content: typing})
			}
			continue
		}
		if account := selection.request.Extensions["account_data"]; !account.Enabled || !selection.includes(account, room.ID, s.IDs) {
			room.TagData, room.MarkedUnread = nil, nil
		}
		// A continuing read reads a conversation again only for a row or a mark after the position. A named room outside that
		// scope, such as a subscribed forum, is read on every poll, so it is sent only when it changed.
		reread := page.Reread != nil && room.IsConversation
		roomView, err := s.room(sess, room, page.RoomFacts, selection.selected[room.ID], delivery, typists[room.ID], aux, reread)
		if err != nil {
			return nil, nil, typistsUntil, false, err
		}
		if roomView != nil {
			rooms[s.IDs.Room(room.ID)] = roomView
		}
	}
	if err := s.removals(sess, page.Left, rooms, selection, delivery); err != nil {
		return nil, nil, typistsUntil, false, err
	}
	extensions, changed, err = s.extensions(page, selection, global, aux)
	return rooms, extensions, typistsUntil, len(rooms) != 0 || changed, err
}

// respond completes a response that goes out, with its position and MSC4559's presence extension. Presence is read for
// the response alone, so it neither ends a long poll nor costs a wake anything. Its visible users are those the request's
// rooms show presence of.
func (s *slidingRoutes) respond(ctx context.Context, sess Session, page app.ConversationSyncPage, selection *slidingSelection,
	delivery *syncDelivery, prior conversationCursor, rooms, extensions map[string]any,
) (map[string]any, error) {
	_, account, err := s.globalSince(sess, page, selection, prior.AccountAcks)
	if err != nil {
		return nil, err
	}
	next := conversationCursor{ConversationSnapshot: page.Next, RoomScope: selection.roomScope, PresenceAcks: prior.PresenceAcks,
		AccountAcks: account}
	if ext := selection.request.Extensions[presenceExtension]; ext.Enabled && s.Presence != nil {
		if page.RoomFacts != nil {
			maps.DeleteFunc(page.RoomFacts.Joined, func(room uuid.UUID, _ []uuid.UUID) bool { return !selection.includes(ext, room, s.IDs) })
		}
		peers, err := s.Presence.ReadMatrixPresence(ctx, page.RoomFacts.PresencePeers(sess.ActorID), s.MaxTimeout)
		if err != nil {
			return nil, err
		}
		var changed []app.MatrixPresence
		if changed, next.PresenceAcks = presenceSince(peers, prior.PresenceAcks, false); len(changed) != 0 {
			extensions[presenceExtension] = s.presenceUpdates(changed)
		}
	}
	pos, err := delivery.seal(ctx, s.Tokens, slidingPosition, next)
	if err != nil {
		return nil, err
	}
	if selection.request.Extensions["to_device"].Enabled {
		extensions["to_device"] = map[string]any{"next_batch": pos, "events": []any{}}
	}
	return map[string]any{"pos": pos, "lists": s.wireLists(selection.windows), "rooms": rooms, "extensions": extensions}, delivery.save(ctx)
}

func (s *slidingRoutes) wireLists(windows map[string]app.SyncListWindow) map[string]any {
	lists := make(map[string]any, len(windows))
	for name, list := range windows {
		ops := make([]any, 0, len(list.Ops))
		for _, op := range list.Ops {
			rooms := make([]string, 0, len(op.Rooms))
			for _, room := range op.Rooms {
				rooms = append(rooms, s.IDs.Room(room))
			}
			ops = append(ops, map[string]any{"op": "SYNC", "range": op.Range, "room_ids": rooms})
		}
		lists[name] = map[string]any{"count": list.Count, "ops": ops}
	}
	return lists
}

func (s *slidingRoutes) room(sess Session, room app.ConversationSyncRoom, facts *app.SyncRoomFacts,
	cfg slidingRoomConfig, delivery *syncDelivery, typing json.RawMessage, aux slidingAuxiliary, reread bool,
) (map[string]any, error) {
	state, err := s.joinedState(sess.ActorID, room, facts)
	if err != nil {
		return nil, err
	}
	limit := (app.ConversationSyncRead{Limit: cfg.TimelineLimit}).TimelineLimit()
	_, seen := delivery.old[room.ID]
	now := time.Now()
	if typing != nil {
		state = append(state, app.SyncStateEvent{Type: "m.typing", Content: typing})
	}
	state = append(state, roomAccountEvents(room)...)
	changed := delivery.selectedChanges(room.ID, state, !seen, limit, cfg.stateSelector(s.IDs.User(sess.ActorID)))
	recorded := &delivery.next.Rooms[len(delivery.next.Rooms)-1] // what a later read keeps of the room (#22)
	recorded.Config = cfg.digest
	if facts != nil {
		recorded.Peers = facts.Joined[room.ID]
	}
	changed = slices.DeleteFunc(changed, func(event app.SyncStateEvent) bool { return aux.take(s.IDs.Room(room.ID), event) })
	timeline, err := s.events(room, true)
	if err != nil {
		return nil, err
	}
	// A conversation read again had a row or a mark after the position. Its unread counts or summary may have changed
	// without a new event (an erasure, the reader's own receipt, a hero's new name), so it is sent with them; the record
	// holds none.
	if seen && !reread && len(changed)+len(timeline)+len(room.Markers) == 0 {
		return nil, nil
	}
	out := map[string]any{
		"timeline": timeline, "limited": room.Limited, "num_live": room.NumLive,
		"bump_stamp": room.Activity, "invited_count": 0,
	}
	if !seen {
		out["initial"] = true
	}
	if len(timeline) != 0 {
		backfill, err := s.backfill(sess.ActorID, room)
		if err != nil {
			return nil, err
		}
		out["prev_batch"] = backfill
	}
	if room.DirectPeer != uuid.Nil {
		out["is_dm"] = true
	}
	s.summaries(room, facts, out)
	var stateEvents = make([]any, 0, len(changed))
	for _, event := range changed {
		if err := slidingRoomField(event, out); err != nil {
			return nil, err
		}
		stateEvents = append(stateEvents, s.stateEvent(room.ID, room.State.CreatedAt, event, now))
	}
	out["required_state"] = stateEvents
	return out, nil
}

func (s *slidingRoutes) summaries(room app.ConversationSyncRoom, facts *app.SyncRoomFacts, out map[string]any) {
	if room.Unread != nil {
		out["notification_count"], out["highlight_count"] = room.Unread.Notifications, room.Unread.Highlights
	}
	if !room.IsConversation {
		return
	}
	out["joined_count"] = room.Others + 1
	if room.State.Name == "" && len(room.Heroes) != 0 {
		heroes := make([]any, 0, len(room.Heroes))
		for _, person := range room.Heroes {
			hero := map[string]any{"user_id": s.IDs.User(person.ActorID)}
			if person.DisplayName != "" {
				hero["displayname"] = person.DisplayName
			}
			if profile := facts.Profiles[person.ActorID]; profile.AvatarLocatorID != nil {
				hero["avatar_url"] = s.IDs.Media(*profile.AvatarLocatorID)
			}
			heroes = append(heroes, hero)
		}
		out["heroes"] = heroes
	}
}

func slidingRoomField(event app.SyncStateEvent, room map[string]any) error {
	var value struct {
		Name string  `json:"name"`
		URL  *string `json:"url"`
	}
	switch event.Type {
	case "m.room.name", "m.room.avatar":
		if err := json.Unmarshal(event.Content, &value); err != nil {
			return err
		}
		if event.Type == "m.room.name" {
			room["name"] = value.Name
		} else {
			room["avatar"] = value.URL
		}
	}
	return nil
}

func (c slidingRoomConfig) stateSelector(viewer string) func(app.SyncStateEvent) bool {
	all := slices.ContainsFunc(c.RequiredState, func(pair []string) bool { return pair[0] == "*" && pair[1] == "*" })
	return func(event app.SyncStateEvent) bool {
		switch event.Type {
		case "m.room.name", "m.room.avatar", "m.room.topic", "m.room.power_levels", "m.typing", roomTagType, markedUnreadType:
			return true
		case "m.room.member":
			// The viewer always receives its own membership. Former member changes
			// clean up state this connection previously saw.
			switch {
			case event.StateKey == viewer, string(event.Content) == `{"membership":"leave"}`, string(event.Content) == `{"membership":"ban"}`:
				return true
			}
		}
		explicit := false
		for _, pair := range c.RequiredState {
			if pair[0] == "*" && pair[1] == "*" {
				continue
			}
			if pair[0] != event.Type && pair[0] != "*" {
				continue
			}
			explicit = true
			if pair[1] == event.StateKey || pair[1] == "*" || pair[1] == "$LAZY" {
				return true
			}
		}
		return all && !explicit
	}
}

func (s *slidingRoutes) removals(sess Session, left []app.MessageRecord, rooms map[string]any,
	selection *slidingSelection, delivery *syncDelivery,
) error {
	delivered := make(map[uuid.UUID]app.MessageRecord, len(left))
	for _, record := range left {
		delivered[record.ScopeID] = record
	}
	renderer := eventRender{Envelopes: s.Envelopes, now: time.Now()}
	for id, keys := range delivery.old {
		if selection.eligible[id] {
			// A POST carries a held room it did not select, for clients whose subscriptions are sticky; a stream keeps its
			// subscriptions itself, so it drops the room and stops reading and watching it (#22).
			if _, selected := selection.selected[id]; !selected && !selection.sticky {
				delivery.next.Rooms = append(delivery.next.Rooms, deliveredRoom{ID: id, Keys: keys})
			}
			continue
		}
		var event map[string]any
		if record, found := delivered[id]; found {
			leave, err := renderer.record(id, record)
			if err != nil {
				return err
			}
			event = leave
		} else {
			event = s.stateEvent(id, renderer.now, app.SyncStateEvent{Type: "m.room.member", StateKey: s.IDs.User(sess.ActorID),
				Content: json.RawMessage(`{"membership":"leave"}`)}, renderer.now)
		}
		rooms[s.IDs.Room(id)] = map[string]any{"timeline": []any{event}, "required_state": []any{event}, "num_live": 1, "limited": false}
	}
	return nil
}

func (s *slidingRoutes) extensions(page app.ConversationSyncPage,
	selection *slidingSelection, global []any, aux slidingAuxiliary,
) (map[string]any, bool, error) {
	out := map[string]any{}
	ext := selection.request.Extensions
	records := eventRender{Envelopes: s.Envelopes}
	changed := false
	if ext["account_data"].Enabled {
		data, markChange, err := s.slidingAccountData(page, selection, global, aux.account)
		if err != nil {
			return nil, false, err
		}
		out["account_data"], changed = data, markChange
	}
	if ext["receipts"].Enabled {
		rooms := map[string]any{}
		for _, room := range page.Rooms {
			if !selection.includes(ext["receipts"], room.ID, s.IDs) {
				continue
			}
			event, err := records.receipts(room.Markers)
			if err != nil {
				return nil, false, err
			}
			if event != nil {
				rooms[s.IDs.Room(room.ID)] = event
			}
		}
		out["receipts"], changed = map[string]any{"rooms": rooms}, changed || len(rooms) != 0
	}
	if ext["typing"].Enabled {
		out["typing"], changed = map[string]any{"rooms": aux.typing}, changed || len(aux.typing) != 0
	}
	if ext["e2ee"].Enabled {
		out["e2ee"] = map[string]any{"device_one_time_keys_count": map[string]int{}, "device_unused_fallback_key_types": []string{},
			"device_lists": map[string][]string{"changed": {}, "left": {}}}
	}
	return out, changed, nil
}

type slidingAuxiliary struct {
	typing  map[string]any
	account map[string][]any // each room's tags and marked-unread flag
}

func (x slidingAuxiliary) take(room string, event app.SyncStateEvent) bool {
	switch event.Type {
	case "m.typing":
		x.typing[room] = map[string]any{"type": event.Type, "content": event.Content}
	case roomTagType, markedUnreadType:
		x.account[room] = append(x.account[room], roomAccountData(event))
	default:
		return false
	}
	return true
}

// globalSince is the account_data extension's global events changed since the position, and the next position's marks.
// Without the extension nothing is sent, so enabling it later sends every event.
func (s *slidingRoutes) globalSince(sess Session, page app.ConversationSyncPage, selection *slidingSelection,
	position string,
) ([]any, string, error) {
	if !selection.request.Extensions["account_data"].Enabled {
		return nil, "", nil
	}
	return s.accountDataSince(sess, page, selection.eligibleConversations, position, false)
}

// slidingAccountData is the extension's response: the global account data changed since the position and the fully-read
// markers of the rooms it covers.
func (s *slidingRoutes) slidingAccountData(page app.ConversationSyncPage, selection *slidingSelection,
	global []any, rooms map[string][]any,
) (map[string]any, bool, error) {
	for _, room := range page.Rooms {
		if !selection.includes(selection.request.Extensions["account_data"], room.ID, s.IDs) {
			continue
		}
		for _, mark := range room.Markers {
			if mark.Kind != "fully_read" {
				continue
			}
			event, err := accountData(mark)
			if err != nil {
				return nil, false, err
			}
			id := s.IDs.Room(room.ID)
			rooms[id] = append(rooms[id], event)
		}
	}
	return map[string]any{"global": global, "rooms": rooms}, len(global) != 0 || len(rooms) != 0, nil
}

func (s *slidingSelection) includes(ext slidingExtension, room uuid.UUID, ids MatrixIDs) bool {
	if _, subscribed := s.subscriptions[room]; subscribed && extensionIncludes(ext.Rooms, ids.Room(room)) {
		return true
	}
	for name, window := range s.windows {
		if extensionIncludes(ext.Lists, name) && slices.Contains(window.IDs, room) {
			return true
		}
	}
	return false
}

func extensionIncludes(selectors []string, value string) bool {
	return selectors == nil || slices.Contains(selectors, "*") || slices.Contains(selectors, value)
}

func (s *slidingRoutes) slidingTyping(ctx context.Context, rooms []app.ConversationSyncRoom,
	selection *slidingSelection,
) (map[uuid.UUID]json.RawMessage, time.Time, error) {
	ext := selection.request.Extensions["typing"]
	if !ext.Enabled {
		return nil, time.Time{}, nil
	}
	if s.typing == nil {
		return nil, time.Time{}, errors.New("sliding sync typing store is unbound")
	}
	ids := make([]uuid.UUID, 0, len(rooms))
	for _, room := range rooms {
		if !room.State.IsSpace && selection.includes(ext, room.ID, s.IDs) {
			ids = append(ids, room.ID)
		}
	}
	return currentTyping(ctx, s.typing, s.IDs, ids)
}
