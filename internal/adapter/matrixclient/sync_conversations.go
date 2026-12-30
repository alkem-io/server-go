package matrixclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type ConversationReader interface {
	ReadConversationSync(context.Context, app.ConversationSyncRead) (app.ConversationSyncPage, error)
	ReadConversationContext(context.Context, app.RoomContextRequest) (app.RoomContextPage, error)
}

type conversationRoutes struct {
	*SyncRoutes
	reader ConversationReader
	wakes  app.StreamWakes
}

const (
	tokenConversationSnapshot   = "snapshot"
	conversationAccountDataPath = "/v3/user/{userId}/account_data/{type}"
	syncRoomsParam              = "io.alkemio.rooms"
)

type conversationCursor struct {
	app.ConversationSnapshot
	Delivery     uuid.UUID `json:"delivery"`
	DeliveryHash string    `json:"delivery_hash,omitempty"`
	RoomScope    string    `json:"room_scope,omitempty"`
	// PresenceAcks is what the connection was sent of each actor's presence (presenceSince).
	PresenceAcks string `json:"presence_acks,omitempty"`
	// AccountAcks is what the connection was sent of each global account data event (accountDataSince).
	AccountAcks string `json:"account_acks,omitempty"`
}

type accountDataEvent struct {
	Type    string `json:"type"`
	Content any    `json:"content"`
}

// globalAccountData is the reader's global account data: m.direct from its chats, the push rules when the read
// loaded the mutes, and each stored preference, m.recent_emoji also under its tuple alias.
func (c *conversationRoutes) globalAccountData(session Session, page app.ConversationSyncPage,
	chats []app.ConversationSyncRoom,
) ([]accountDataEvent, error) {
	events := []accountDataEvent{{directAccountDataType, c.directRooms(chats)}}
	if page.MutedRooms != nil { // existing sessions need the default rules even when no rooms are muted
		rules, err := c.IDs.pushRules(session.ActorID, page.MutedRooms)
		if err != nil {
			return nil, err
		}
		events = append(events, accountDataEvent{pushRulesType, rules})
	}
	for _, binding := range preferenceBindings {
		content, present := page.Preferences[binding.name]
		if !present {
			continue
		}
		events = append(events, accountDataEvent{binding.wireType(session.DeviceID), content})
		if binding.name == "recent_emoji" {
			alias, err := recentEmojiTupleContent(content)
			if err != nil {
				return nil, err
			}
			events = append(events, accountDataEvent{recentEmojiAlias, alias})
		}
	}
	return events, nil
}

// accountDataSince returns the global account data events whose content differs from what the position says the
// connection was sent, and the next position: a short mark per event type, as presenceSince keeps per actor. Refresh,
// or a position without marks, sends every event; an event no longer stored loses its mark, so it is sent again when
// it returns.
func (c *conversationRoutes) accountDataSince(session Session, page app.ConversationSyncPage, chats []app.ConversationSyncRoom,
	position string, refresh bool,
) ([]any, string, error) {
	events, err := c.globalAccountData(session, page, chats)
	if err != nil {
		return nil, "", err
	}
	marks := make(map[string]string)
	for _, entry := range strings.Split(position, ",") {
		if key, mark, ok := strings.Cut(entry, ":"); ok {
			marks[key] = mark
		}
	}
	changed, entries := make([]any, 0, len(events)), make([]string, 0, len(events))
	for _, event := range events {
		content, err := json.Marshal(event.Content)
		if err != nil {
			return nil, "", err
		}
		typ, sum := sha256.Sum256([]byte(event.Type)), sha256.Sum256(content)
		key, mark := b64.EncodeToString(typ[:6]), b64.EncodeToString(sum[:6])
		if refresh || marks[key] != mark {
			changed = append(changed, event)
		}
		entries = append(entries, key+":"+mark)
	}
	slices.Sort(entries)
	return changed, strings.Join(entries, ","), nil
}

func (s *SyncRoutes) ConversationStrictRoutes(reader ConversationReader, wakes app.StreamWakes) func(chi.Router) {
	c := &conversationRoutes{SyncRoutes: s, reader: reader, wakes: wakes}
	return func(r chi.Router) {
		s.Calling.clientRoutes(s.IDs)(r)
		r.Get("/v3/sync", c.sync)
		r.Get("/v3/joined_rooms", c.joinedRooms)
		if s.Presence != nil {
			r.Get(presenceStatusPath, s.getPresence)
			r.Put(presenceStatusPath, s.putPresence)
		}
		if s.Sync != nil {
			s.memberRoutes(r)
		}
		if s.RoomTags != nil {
			s.roomTagRoutes(r)
			s.pushRuleRoutes(r)
		}
		r.Post("/v3/user/{userId}/filter", s.createFilter)
		r.Get("/v3/user/{userId}/filter/{filterId}", s.getFilter)
		r.Get(conversationAccountDataPath, c.getConversationAccountData)
		r.Put(conversationAccountDataPath, func(w http.ResponseWriter, r *http.Request) {
			putAccountData(w, r, c.IDs, c.MaxRequestBytes, c.Preferences, c.Logger)
		})
	}
}

func (s *SyncRoutes) ConversationPeekRoutes(reader ConversationReader) func(chi.Router) {
	c := &conversationRoutes{SyncRoutes: s, reader: reader}
	return func(r chi.Router) {
		c.threadRoutes(r)
		if s.Sync != nil {
			s.stateRoutes(r)
		}
		r.Get("/v3/rooms/{roomId}/messages", c.history)
		r.Get("/v3/rooms/{roomId}/event/{eventId}", func(w http.ResponseWriter, r *http.Request) {
			s.serveContext(w, r, false, reader.ReadConversationContext)
		})
		r.Get("/v3/rooms/{roomId}/context/{eventId}", func(w http.ResponseWriter, r *http.Request) {
			s.serveContext(w, r, true, reader.ReadConversationContext)
		})
	}
}

// syncRoomScope is every session's sync room set: the reader's direct and group chats plus the named rooms, sorted
// and deduplicated, with the hash a position keeps so a changed set restarts the sync. Nothing named means chats only.
func syncRoomScope(ids MatrixIDs, requested []string) ([]uuid.UUID, string, error) {
	rooms := make([]uuid.UUID, 0, len(requested))
	for _, raw := range requested {
		if raw == "" {
			continue
		}
		id, err := ids.ParseRoom(raw)
		if err != nil {
			return nil, "", InvalidParam("room ID")
		}
		rooms = append(rooms, id)
	}
	slices.SortFunc(rooms, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	rooms = slices.Compact(rooms)
	hash := sha256.New()
	for _, id := range rooms {
		_, _ = hash.Write(id[:])
	}
	return rooms, b64.EncodeToString(hash.Sum(nil)), nil
}

func (c *conversationRoutes) sync(w http.ResponseWriter, r *http.Request) {
	sess, ok := c.session(w, r)
	if !ok {
		return
	}
	query := r.URL.Query()
	mode, err := syncPresenceMode(query, nil)
	if err != nil {
		WriteError(w, err)
		return
	}
	filter, err := c.filterFor(sess, query.Get("filter"))
	if err != nil {
		WriteError(w, err)
		return
	}
	rooms, roomScope, err := syncRoomScope(c.IDs, query[syncRoomsParam])
	if err != nil {
		WriteError(w, err)
		return
	}
	req := app.ConversationSyncRead{Limit: filter.Limit, Preferences: c.Preferences != nil, Markers: true,
		Roster: c.Sync != nil, Lazy: filter.Lazy, RoomTags: c.RoomTags != nil, Unread: true, ThreadUnread: filter.ThreadUnread,
		ConversationRooms: rooms}
	var position conversationCursor
	token := query.Get("since")
	if token != "" && c.Tokens.open(token, tokenConversationSnapshot, &position) == nil && position.RoomScope == roomScope {
		req.Since = &position.ConversationSnapshot
	} else {
		position = conversationCursor{}
	}
	delivery, err := c.classicDelivery(r.Context(), sess, position, &req, mode)
	if err != nil {
		c.fail(w, "read Matrix delivery state", err)
		return
	}
	// A continuing sync reads only the rooms changed after its position and keeps the others as delivered (#325).
	req.KeepDelivered = req.DeliveredMembers != nil && query.Get("full_state") != "true"
	wait, err := c.syncWait(query)
	if err != nil {
		WriteError(w, err)
		return
	}
	page, err := c.poll(r.Context(), req, sess, wait, delivery, position)
	if err != nil {
		if r.Context().Err() == nil {
			c.fail(w, "read conversation sync", err)
		}
		return
	}
	reset := token != "" && !page.Next.SameCluster(req.Since)
	c.writeSync(w, r, sess, page, roomScope, reset, delivery, position)
}

// syncWait is the long poll the request's timeout asks for, capped by the configured maximum.
func (s *SyncRoutes) syncWait(query url.Values) (time.Duration, error) {
	raw := query.Get("timeout")
	if raw == "" {
		return 0, nil
	}
	ms, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || ms < 0 {
		return 0, InvalidParam("timeout")
	}
	return min(time.Duration(ms)*time.Millisecond, s.MaxTimeout), nil
}

// joinedRooms answers the rooms a full sync naming no rooms shows as joined, the reader's chats: it reads them through the
// sync's own room read and room scope, asking for no timeline, markers or other room data.
func (c *conversationRoutes) joinedRooms(w http.ResponseWriter, r *http.Request) {
	if _, ok := c.session(w, r); !ok {
		return
	}
	page, err := c.reader.ReadConversationSync(r.Context(), app.ConversationSyncRead{OmitPosition: true, ConversationRooms: []uuid.UUID{}})
	if err != nil {
		c.fail(w, "read joined rooms", err)
		return
	}
	rooms := make([]string, 0, len(page.Rooms))
	for _, room := range page.Rooms {
		rooms = append(rooms, c.IDs.Room(room.ID))
	}
	WriteJSON(w, http.StatusOK, map[string][]string{"joined_rooms": rooms})
}

func (c *conversationRoutes) classicDelivery(ctx context.Context, sess Session, position conversationCursor,
	req *app.ConversationSyncRead, mode string,
) (*syncDelivery, error) {
	if c.Deliveries == nil {
		return nil, nil
	}
	delivery, err := startSyncDelivery(ctx, c.Deliveries, position, sess.DeviceID, "classic", "")
	if err != nil {
		return nil, err
	}
	if delivery.previous == nil {
		req.Since = nil
	} else {
		req.DeliveredMembers, req.DeliveredPeers = delivery.deliveredMembers(c.IDs), delivery.peers
	}
	if c.Presence != nil {
		delivery.presence = mode
		req.PresenceWait = c.MaxTimeout
	}
	return delivery, nil
}

func (c *conversationRoutes) poll(ctx context.Context, req app.ConversationSyncRead, sess Session,
	wait time.Duration, delivery *syncDelivery, prior conversationCursor,
) (app.ConversationSyncPage, error) {
	if req.Since == nil || wait <= 0 {
		page, _, err := c.readClassicPage(ctx, req, app.ConversationSyncPage{}, true)
		return page, err
	}
	ready, watch, unsubscribe := c.wakes.SubscribeActor(sess.ActorID)
	req.WatchRooms = watch
	defer unsubscribe()
	timer := time.NewTimer(wait)
	defer timer.Stop()

	var page app.ConversationSyncPage
	reread := true
	for {
		var err error
		var typistsUntil time.Time
		page, typistsUntil, err = c.readClassicPage(ctx, req, page, reread)
		if err != nil || wait == 0 || !page.Next.SameCluster(req.Since) || len(page.Left) != 0 || slices.ContainsFunc(page.Rooms, hasConversationEvents) {
			return page, err
		}
		if changed, err := c.globalChanged(sess, page, prior); err != nil || changed {
			return page, err
		}
		changed, err := c.hasClassicChanges(sess.ActorID, page, delivery)
		if err != nil || changed {
			return page, err
		}
		var timedOut bool
		if timedOut, reread, err = waitForSync(ctx, ready, timer.C, expiryOf(typistsUntil)); err != nil {
			return app.ConversationSyncPage{}, err
		}
		if timerAnswers(timedOut, reread, &wait) { // its position is the next start
			return page, nil
		}
	}
}

// globalChanged reports whether a visible actor's presence or the global account data differs from what the position
// says the connection was sent.
func (c *conversationRoutes) globalChanged(sess Session, page app.ConversationSyncPage, prior conversationCursor) (bool, error) {
	if changed, _ := presenceSince(classicPresence(page), prior.PresenceAcks, false); len(changed) != 0 {
		return true, nil
	}
	account, _, err := c.accountDataSince(sess, page, page.Rooms, prior.AccountAcks, false)
	return len(account) != 0, err
}

func (c *conversationRoutes) hasClassicChanges(actor uuid.UUID, page app.ConversationSyncPage, delivery *syncDelivery) (bool, error) {
	if hasClassicRoomChanges(page.Rooms, delivery) || delivery.hasTypingChange(page.Typing) {
		return true, nil
	}
	if delivery == nil {
		return false, nil
	}
	probe := *delivery
	probe.next.Rooms = nil
	for _, room := range page.Rooms {
		if page.Reread != nil && !page.Reread[room.ID] {
			continue // kept as delivered: no row or change mark after the position
		}
		state, _, err := c.classicRoomState(actor, room, page.RoomFacts)
		if err != nil {
			return false, err
		}
		if len(probe.changes(room.ID, state, false)) != 0 {
			return true, nil
		}
	}
	return false, nil
}

func (c *conversationRoutes) writeSync(w http.ResponseWriter, r *http.Request, session Session,
	page app.ConversationSyncPage, roomScope string, reset bool, delivery *syncDelivery, prior conversationCursor,
) {
	join := make(map[string]any, len(page.Rooms))
	refresh := reset || r.URL.Query().Get("full_state") == "true"
	for _, room := range page.Rooms {
		if page.Reread != nil && !page.Reread[room.ID] {
			c.keepRoom(join, room.ID, delivery, page.Typing[room.ID])
			continue
		}
		timeline, err := c.syncTimeline(session.ActorID, room, reset)
		if err != nil {
			c.fail(w, "render conversation timeline", err)
			return
		}
		body, err := c.joinedRoom(session.ActorID, room, timeline, page.RoomFacts, delivery, refresh, page.Typing[room.ID])
		if err != nil {
			c.fail(w, "render room state", err)
			return
		}
		if body != nil {
			join[c.IDs.Room(room.ID)] = body
		}
	}
	account, accountAcks, err := c.accountDataSince(session, page, page.Rooms, prior.AccountAcks, refresh)
	if err != nil {
		c.fail(w, "render account data", err)
		return
	}
	leave, err := c.leftRooms(page.Left)
	if err != nil {
		c.fail(w, "render conversation leave", err)
		return
	}
	if delivery != nil {
		c.appendRevokedRooms(leave, session, delivery.lostRooms())
	}
	// A first sync sends every visible actor, offline ones included.
	changed, acks := presenceSince(classicPresence(page), prior.PresenceAcks, refresh || prior.ConversationSnapshot == app.ConversationSnapshot{})
	next, err := delivery.seal(r.Context(), c.Tokens, tokenConversationSnapshot,
		conversationCursor{ConversationSnapshot: page.Next, RoomScope: roomScope, PresenceAcks: acks, AccountAcks: accountAcks})
	if err != nil {
		c.fail(w, "seal conversation snapshot", err)
		return
	}
	if delivery != nil {
		if err := delivery.save(r.Context()); err != nil {
			WriteError(w, err)
			return
		}
	}
	WriteJSON(w, http.StatusOK, classicBody(next, join, leave, account, c.classicPresenceEvents(changed)))
}

// keepRoom carries the delivered state of a room this response did not read again; only its typists can have changed,
// and then it sends them alone.
func (c *conversationRoutes) keepRoom(join map[string]any, room uuid.UUID, delivery *syncDelivery, typing json.RawMessage) {
	if typing = delivery.carry(room, typing); typing != nil {
		join[c.IDs.Room(room)] = map[string]any{"timeline": map[string]any{"events": []any{}, "limited": false},
			"state": map[string]any{"events": []any{}}, "ephemeral": map[string]any{"events": []any{typingEvent(typing)}}}
	}
}

func (c *conversationRoutes) syncTimeline(actor uuid.UUID, room app.ConversationSyncRoom, reset bool) (map[string]any, error) {
	events, err := c.events(room, true)
	if err != nil {
		return nil, err
	}
	limited := room.Limited || reset
	timeline := map[string]any{"events": events, "limited": limited}
	if len(events) != 0 {
		timeline["prev_batch"], err = c.backfill(actor, room)
	}
	return timeline, err
}

func (c *conversationRoutes) appendRevokedRooms(leave map[string]any, session Session, rooms []uuid.UUID) {
	now := time.Now()
	for _, id := range rooms {
		room := c.IDs.Room(id)
		if _, present := leave[room]; present {
			continue
		}
		event := c.stateEvent(id, now, app.SyncStateEvent{
			Type: "m.room.member", StateKey: c.IDs.User(session.ActorID),
			Content: json.RawMessage(`{"membership":"leave"}`),
		}, now)
		leave[room] = map[string]any{
			"state":    map[string]any{"events": []any{}},
			"timeline": map[string]any{"events": []any{event}, "limited": false},
		}
	}
}

func (c *conversationRoutes) leftRooms(records []app.MessageRecord) (map[string]any, error) {
	render := eventRender{Envelopes: c.Envelopes, now: time.Now()}
	left := make(map[string]any, len(records))
	for _, record := range records {
		event, err := render.record(record.ScopeID, record)
		if err != nil {
			return nil, err
		}
		left[c.IDs.Room(record.ScopeID)] = map[string]any{
			"state":    map[string]any{"events": []any{}},
			"timeline": map[string]any{"events": []any{event}, "limited": false},
		}
	}
	return left, nil
}

func (c *conversationRoutes) getConversationAccountData(w http.ResponseWriter, r *http.Request) {
	ctx, session, err := verifiedAccountOwner(r, c.IDs)
	if err != nil {
		WriteError(w, err)
		return
	}
	typ := PathParam(r, "type")
	if typ == directAccountDataType {
		page, err := c.reader.ReadConversationSync(ctx, app.ConversationSyncRead{ConversationRooms: []uuid.UUID{}})
		if err != nil {
			c.fail(w, "read direct account data", err)
			return
		}
		WriteJSON(w, http.StatusOK, c.directRooms(page.Rooms))
		return
	}
	name := preferenceName(typ, session.DeviceID)
	if name == "" || c.Preferences == nil {
		WriteError(w, NotFound("account data not found"))
		return
	}
	values, err := c.Preferences.ReadMatrixPreferences(ctx)
	if err != nil {
		c.fail(w, "read Matrix preferences", err)
		return
	}
	content, found := values[name]
	if !found {
		WriteError(w, NotFound("account data not found"))
		return
	}
	if typ == recentEmojiAlias {
		content, err = recentEmojiTupleContent(content)
		if err != nil {
			c.fail(w, "render recent emoji", err)
			return
		}
	}
	WriteJSON(w, http.StatusOK, content)
}

func (c *conversationRoutes) directRooms(rooms []app.ConversationSyncRoom) map[string][]string {
	direct := make(map[string][]string)
	for _, room := range rooms {
		if room.DirectPeer != uuid.Nil {
			peer := c.IDs.User(room.DirectPeer)
			direct[peer] = append(direct[peer], c.IDs.Room(room.ID))
		}
	}
	for _, rooms := range direct { // sorted, so the content and its mark do not follow the read's order
		slices.Sort(rooms)
	}
	return direct
}

func (c *conversationRoutes) joinedRoom(actor uuid.UUID, room app.ConversationSyncRoom, timeline map[string]any, facts *app.SyncRoomFacts,
	delivery *syncDelivery, refresh bool, typing json.RawMessage,
) (map[string]any, error) {
	events, body, err := c.classicRoomState(actor, room, facts)
	if err != nil {
		return nil, err
	}
	events = append(events, roomAccountEvents(room)...)
	if typing != nil {
		events = append(events, app.SyncStateEvent{Type: "m.typing", Content: typing})
	}
	if delivery != nil {
		events = delivery.changes(room.ID, events, refresh)
		if facts != nil {
			delivery.readPeers(room.ID, facts.Joined[room.ID])
		}
		if !refresh && len(events) == 0 && len(room.Timeline) == 0 && len(room.Markers) == 0 && !room.Limited {
			return nil, nil
		}
	}
	now := time.Now()
	var account []any
	var typists json.RawMessage
	state := make([]any, 0, len(events))
	for _, event := range events {
		switch event.Type {
		case classicRoomMetadataKey:
			// The delivery digest tracks metadata rendered below.
		case roomTagType, markedUnreadType:
			account = append(account, roomAccountData(event))
		case "m.typing":
			typists = event.Content
		default:
			state = append(state, c.stateEvent(room.ID, room.State.CreatedAt, event, now))
		}
	}
	body["timeline"], body["state"] = timeline, map[string]any{"events": state}
	if err := c.addRoomMarkers(body, room.Markers, account, typists); err != nil {
		return nil, err
	}
	return body, nil
}

// Unread counts and room summaries can change without a new timeline or state event, so the room's digest holds them.
// Markers stay out of it: they are only those new since the position, so a digest holding them would differ again on
// the next read, which finds none, and answer that poll at once with nothing new.
func (c *conversationRoutes) classicRoomState(actor uuid.UUID, room app.ConversationSyncRoom, facts *app.SyncRoomFacts) ([]app.SyncStateEvent, map[string]any, error) {
	events, err := c.joinedState(actor, room, facts)
	if err != nil {
		return nil, nil, err
	}
	body := make(map[string]any)
	if room.Unread != nil {
		body["unread_notifications"] = room.Unread
	}
	if len(room.UnreadThreads) != 0 {
		threads := make(map[string]app.ConversationUnread, len(room.UnreadThreads))
		for id, count := range room.UnreadThreads {
			threads[Event(id)] = count
		}
		body["unread_thread_notifications"] = threads
	}
	if room.IsConversation && room.State.Name == "" {
		heroes := make([]string, 0, len(room.Heroes))
		for _, hero := range room.Heroes {
			heroes = append(heroes, c.IDs.User(hero.ActorID))
		}
		body["summary"] = map[string]any{"m.heroes": heroes, "m.joined_member_count": room.Others + 1}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, nil, err
	}
	return append(events, app.SyncStateEvent{Type: classicRoomMetadataKey, Content: raw}), body, nil
}

func typingEvent(typists json.RawMessage) map[string]any {
	return map[string]any{"type": "m.typing", "content": typists}
}

func (c *conversationRoutes) addRoomMarkers(body map[string]any, marks []app.SyncStateRecord, account []any, typing json.RawMessage) error {
	var ephemeral []any
	if len(typing) != 0 {
		ephemeral = append(ephemeral, typingEvent(typing))
	}
	render := eventRender{Envelopes: c.Envelopes}
	for _, mark := range marks {
		switch mark.Kind {
		case "fully_read":
			event, err := accountData(mark)
			if err != nil {
				return err
			}
			account = append(account, event)
		case "receipt", "private_receipt":
			// A main, threaded or unthreaded receipt can refer to the same event.
			// Separate events preserve each category at the same Matrix map key.
			event, err := render.receipts([]app.SyncStateRecord{mark})
			if err != nil {
				return err
			}
			ephemeral = append(ephemeral, event)
		}
	}
	if len(ephemeral) > 0 {
		body["ephemeral"] = map[string]any{"events": ephemeral}
	}
	if len(account) > 0 {
		body["account_data"] = map[string]any{"events": account}
	}
	return nil
}

func (c *conversationRoutes) joinedState(actor uuid.UUID, room app.ConversationSyncRoom, facts *app.SyncRoomFacts) ([]app.SyncStateEvent, error) {
	computed := (ComputedStateEvents{IDs: c.IDs}).stateEvents(room.State)
	if facts != nil {
		membership, ok := facts.Members[room.ID]
		if !ok || !membership.Joined {
			return nil, errors.New("joined room has no current roster")
		}
		states := SyncStates{IDs: c.IDs}
		return states.roomEvents(room.ID, computed, membership, facts)
	}
	if c.Sync != nil {
		return nil, errors.New("sync reader did not load the room roster")
	}
	membership := app.RoomMembership{Members: []app.RoomMember{{ActorID: actor, Membership: "join"}}}
	profiles := map[uuid.UUID]app.SyncProfile{actor: {DisplayName: room.ViewerName}}
	for _, hero := range room.Heroes {
		membership.Members = append(membership.Members, app.RoomMember{ActorID: hero.ActorID, Membership: "join"})
		profiles[hero.ActorID] = app.SyncProfile{DisplayName: hero.DisplayName}
	}
	members, err := memberEvents(c.IDs, membership, profiles)
	return append(computed, members...), err
}

func hasConversationEvents(room app.ConversationSyncRoom) bool {
	return len(room.Timeline) > 0 || len(room.Markers) > 0
}

func (c *conversationRoutes) history(w http.ResponseWriter, r *http.Request) {
	sess, ok := c.session(w, r)
	if !ok {
		return
	}
	roomID, err := c.IDs.ParseRoom(PathParam(r, "roomId"))
	if err != nil {
		WriteError(w, InvalidParam("room ID"))
		return
	}
	query := r.URL.Query()
	forward, limit, err := historyPaging(query)
	if err != nil {
		WriteError(w, err)
		return
	}
	req := app.ConversationSyncRead{Room: &roomID, Limit: limit, OmitPosition: true}
	from := query.Get("from")
	switch {
	case forward:
		err = c.forwardHistoryCursor(sess.ActorID, roomID, from, &req)
	case from != "":
		req.Before, _, err = c.Tokens.openRoomPosition(sess.ActorID, roomID, from)
	}
	if err != nil {
		WriteError(w, InvalidParam("history token"))
		return
	}
	page, err := c.reader.ReadConversationSync(r.Context(), req)
	if errors.Is(err, domain.ErrInvalid) {
		WriteError(w, InvalidParam("history snapshot"))
		return
	}
	if err != nil {
		c.fail(w, "read conversation history", err)
		return
	}
	if len(page.Rooms) == 0 {
		WriteError(w, refusal(sess, Forbidden("not a readable room")))
		return
	}
	room := page.Rooms[0]
	events, err := c.events(room, forward)
	if err != nil {
		c.fail(w, "render conversation history", err)
		return
	}
	body := map[string]any{"start": from, "chunk": events}
	if room.Limited {
		index := len(room.Timeline) - 1
		if forward {
			index = 0
		}
		boundary := room.Timeline[index].OriginServerTS.UnixMilli()
		end, err := c.Tokens.seal(tokenBackfill, backfillBody{
			A: sess.ActorID, R: roomID, C: strconv.FormatInt(boundary, 10), Since: req.Since,
		})
		if err != nil {
			c.fail(w, "seal conversation history", err)
			return
		}
		body["end"] = end
	}
	WriteJSON(w, http.StatusOK, body)
}

func (c *conversationRoutes) forwardHistoryCursor(actor, room uuid.UUID, token string, req *app.ConversationSyncRead) error {
	req.After = new(int64)
	if token == "" {
		return nil
	}
	var pos conversationCursor
	if c.Tokens.open(token, tokenConversationSnapshot, &pos) == nil && pos.Snapshot != "" {
		req.Since = &pos.ConversationSnapshot
		return nil
	}
	var err error
	req.After, req.Since, err = c.Tokens.openRoomPosition(actor, room, token)
	return err
}

func (c *conversationRoutes) backfill(actor uuid.UUID, room app.ConversationSyncRoom) (string, error) {
	boundary := room.Timeline[len(room.Timeline)-1].OriginServerTS.UnixMilli()
	return c.Tokens.SealBackfill(actor, room.ID, strconv.FormatInt(boundary, 10))
}

func (c *conversationRoutes) events(room app.ConversationSyncRoom, forward bool) ([]any, error) {
	render := eventRender{Envelopes: c.Envelopes, now: time.Now()}
	output := make([]any, 0, len(room.Timeline))
	for _, rec := range room.Timeline {
		event, err := render.record(room.ID, rec)
		if err != nil {
			return nil, err
		}
		output = append(output, event)
	}
	if forward {
		slices.Reverse(output)
	}
	return output, nil
}
