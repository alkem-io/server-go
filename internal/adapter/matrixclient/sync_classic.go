package matrixclient

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

// SyncService is the application service behind the sync and timeline routes.
type SyncService interface {
	RoomMessages(ctx context.Context, req app.RoomMessagesRequest) (app.RoomMessagesPage, error)
	AccountData(ctx context.Context, q app.AccountDataQuery) (app.SyncStateRecord, error)
	RoomContext(ctx context.Context, req app.RoomContextRequest) (app.RoomContextPage, error)
	RoomState(ctx context.Context, actor, room uuid.UUID) (app.RoomStateView, error)
}

// SyncRoutes serves through the shared Envelopes, the same value M3 measures admissions with.
type SyncRoutes struct {
	Envelopes
	Sync            SyncService
	ThreadReads     ConversationThreadReader
	Preferences     MatrixPreferences
	Presence        MatrixPresenceWriter
	RoomTags        MatrixRoomTags
	Deliveries      matrixDeliveryStore
	Typing          app.SyncTyping
	TypingWakes     app.SyncWakes
	Tokens          *SyncTokens
	Calling         CallProtocol
	MaxTimeout      time.Duration
	MaxRequestBytes int64
	Logger          *zap.Logger
}

// Strict are the session routes, behind the strict bearer: sync connections, filters, rosters and the actor's own
// account data. They have no anonymous form.
func (s *SyncRoutes) Strict(r chi.Router) {
	s.threadRoutes(r)
	r.Post("/v3/user/{userId}/filter", s.createFilter)
	r.Get("/v3/user/{userId}/filter/{filterId}", s.getFilter)
	s.memberRoutes(r)
	r.Get("/v3/user/{userId}/account_data/{type}", s.getAccountData)
	r.Get("/v3/user/{userId}/rooms/{roomId}/account_data/{type}", s.getAccountData)
}

// Peek are exactly the signed-out parity routes (cs-subset-design §2: room messages, state, context, relations and
// threads, plus the single event): absent credentials read as the canonical anonymous actor under the same fresh verdicts. The bearer
// middleware's anonymous allowance must name exactly these.
func (s *SyncRoutes) Peek(r chi.Router) {
	r.Get("/v3/rooms/{roomId}/messages", s.roomMessages)
	r.Get("/v3/rooms/{roomId}/event/{eventId}", s.roomEvent)
	r.Get("/v3/rooms/{roomId}/context/{eventId}", s.roomContext)
	s.stateRoutes(r)
}

// classicFilter is the normalized subset of a Matrix filter the pinned clients use.
type classicFilter struct {
	Limit        int  `json:"l"`
	Lazy         bool `json:"z,omitempty"`
	ThreadUnread bool `json:"u,omitempty"`
}

// defaultTimelineLimit is Synapse's default and the prototype's, which the pinned clients were captured against.
const defaultTimelineLimit = 10

func parseFilter(raw []byte) (classicFilter, error) {
	var body struct {
		Room struct {
			Timeline struct {
				Limit        *int            `json:"limit"`
				ThreadUnread json.RawMessage `json:"unread_thread_notifications"`
			} `json:"timeline"`
			State struct {
				LazyLoadMembers bool `json:"lazy_load_members"`
			} `json:"state"`
		} `json:"room"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return classicFilter{}, BadJSON("malformed filter")
	}
	f := classicFilter{Limit: defaultTimelineLimit, Lazy: body.Room.State.LazyLoadMembers}
	if flag := body.Room.Timeline.ThreadUnread; flag != nil {
		if string(flag) == "null" || json.Unmarshal(flag, &f.ThreadUnread) != nil {
			return classicFilter{}, BadJSON("malformed unread_thread_notifications filter")
		}
	}
	if l := body.Room.Timeline.Limit; l != nil {
		if *l < 0 {
			return classicFilter{}, InvalidParam("negative timeline limit")
		}
		f.Limit = *l
	}
	return f, nil
}

func (s *SyncRoutes) createFilter(w http.ResponseWriter, r *http.Request) {
	_, sess, err := verifiedAccountOwner(r, s.IDs)
	if err != nil {
		WriteError(w, err)
		return
	}
	raw, err := readBody(r)
	if err != nil {
		WriteError(w, BadJSON("unreadable body"))
		return
	}
	f, err := parseFilter(raw)
	if err != nil {
		WriteError(w, err)
		return
	}
	token, err := s.Tokens.SealFilter(sess.ActorID, f)
	if err != nil {
		s.fail(w, "seal sync filter", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]string{"filter_id": token})
}

func (s *SyncRoutes) getFilter(w http.ResponseWriter, r *http.Request) {
	_, sess, err := verifiedAccountOwner(r, s.IDs)
	if err != nil {
		WriteError(w, err)
		return
	}
	f, err := s.Tokens.openFilter(sess.ActorID, PathParam(r, "filterId"))
	if err != nil {
		WriteError(w, NotFound("unknown filter"))
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"room": map[string]any{
		"timeline": map[string]any{"limit": f.Limit, "unread_thread_notifications": f.ThreadUnread},
		"state":    map[string]any{"lazy_load_members": f.Lazy}}})
}

// filterFor accepts the captured inline filter on the first request and the actor-bound filter ID afterwards.
func (s *SyncRoutes) filterFor(sess Session, raw string) (classicFilter, error) {
	switch {
	case raw == "":
		return classicFilter{Limit: defaultTimelineLimit}, nil
	case strings.HasPrefix(raw, "{"):
		return parseFilter([]byte(raw))
	}
	f, err := s.Tokens.openFilter(sess.ActorID, raw)
	if err != nil {
		return classicFilter{}, InvalidParam("unknown filter")
	}
	return f, nil
}

func classicBody(next string, join, leave map[string]any, global, presence []any) map[string]any {
	return map[string]any{
		"next_batch":                       next,
		"rooms":                            map[string]any{"join": join, "leave": leave, "invite": map[string]any{}},
		"account_data":                     map[string]any{"events": global},
		"presence":                         map[string]any{"events": presence},
		"to_device":                        map[string]any{"events": []any{}},
		"device_lists":                     map[string]any{"changed": []any{}, "left": []any{}},
		"device_one_time_keys_count":       map[string]any{},
		"device_unused_fallback_key_types": []any{},
	}
}

func (s *SyncRoutes) stateEvent(room uuid.UUID, at time.Time, st app.SyncStateEvent, now time.Time) map[string]any {
	rid := s.IDs.Room(room)
	sender := s.IDs.User(s.IDs.System)
	eventID := computedStateEventID(rid, st)
	if st.EventID != uuid.Nil {
		sender, eventID, at = s.IDs.User(st.Ref), Event(st.EventID), st.At
	}
	if st.Type == "m.room.member" {
		sender = st.StateKey
	}
	return map[string]any{"type": st.Type, "state_key": st.StateKey, "sender": sender, "content": st.Content,
		"room_id": rid, "event_id": eventID, "origin_server_ts": at.UnixMilli(),
		"unsigned": map[string]any{"age": now.Sub(at).Milliseconds()}}
}

func computedStateEventID(room string, st app.SyncStateEvent) string {
	sum := sha256.Sum256([]byte(room + "\x00" + st.Type + "\x00" + st.StateKey + "\x00" + string(st.Content)))
	return "$st" + b64.EncodeToString(sum[:18])
}

func (s *SyncRoutes) session(w http.ResponseWriter, r *http.Request) (Session, bool) {
	sess, ok := SessionFrom(r.Context())
	if !ok {
		s.fail(w, "matrix route without a verified session", errors.New("bearer middleware missing"))
	}
	return sess, ok
}

func (s *SyncRoutes) fail(w http.ResponseWriter, what string, err error) {
	s.Logger.Error(what, zap.Error(err))
	WriteError(w, err)
}

func readBody(r *http.Request) ([]byte, error) {
	defer func() { _ = r.Body.Close() }()
	return io.ReadAll(io.LimitReader(r.Body, 1<<16))
}
