package matrixclient

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *SyncRoutes) memberRoutes(r chi.Router) {
	r.Get("/v3/rooms/{roomId}/members", s.roomMembers)
	r.Get("/v3/rooms/{roomId}/joined_members", s.joinedMembers)
}

func (s *SyncRoutes) stateRoutes(r chi.Router) {
	r.Get("/v3/rooms/{roomId}/state", s.roomState)
	r.Get("/v3/rooms/{roomId}/state/{eventType}", s.roomStateEvent)
	r.Get("/v3/rooms/{roomId}/state/{eventType}/{stateKey}", s.roomStateEvent)
}

// roomState serves GET /rooms/{roomId}/state: the room's complete current (B′) state.
func (s *SyncRoutes) roomState(w http.ResponseWriter, r *http.Request) {
	room, view, ok := s.loadRoomState(w, r)
	if !ok {
		return
	}
	now := time.Now()
	out := make([]any, 0, len(view.Events))
	for _, ev := range view.Events {
		out = append(out, s.stateEvent(room, now, ev, now))
	}
	WriteJSON(w, http.StatusOK, out)
}

// roomStateEvent serves GET /rooms/{roomId}/state/{eventType}[/{stateKey}]: one current value's content.
func (s *SyncRoutes) roomStateEvent(w http.ResponseWriter, r *http.Request) {
	_, view, ok := s.loadRoomState(w, r)
	if !ok {
		return
	}
	typ, key := PathParam(r, "eventType"), PathParam(r, "stateKey")
	for _, ev := range view.Events {
		if ev.Type == typ && ev.StateKey == key {
			WriteJSON(w, http.StatusOK, ev.Content)
			return
		}
	}
	WriteError(w, NotFound("state event not found"))
}

// roomMembers serves the current roster under current READ; it validates a supplied at as a Classic snapshot token.
func (s *SyncRoutes) roomMembers(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.session(w, r); !ok {
		return
	}
	q := r.URL.Query()
	if at := q.Get("at"); at != "" {
		var snapshot app.ConversationSnapshot
		if err := s.Tokens.open(at, tokenConversationSnapshot, &snapshot); err != nil || snapshot.Snapshot == "" {
			WriteError(w, InvalidParam("at token"))
			return
		}
	}
	room, view, ok := s.loadRoomState(w, r)
	if !ok {
		return
	}
	now := time.Now()
	chunk := []any{}
	for _, ev := range view.Events {
		if ev.Type != "m.room.member" {
			continue
		}
		var c struct {
			Membership string `json:"membership"`
		}
		if json.Unmarshal(ev.Content, &c) != nil {
			s.fail(w, "room members", errors.New("member event without membership"))
			return
		}
		if m := q.Get("membership"); m != "" && c.Membership != m {
			continue
		}
		if m := q.Get("not_membership"); m != "" && c.Membership == m {
			continue
		}
		chunk = append(chunk, s.stateEvent(room, now, ev, now))
	}
	WriteJSON(w, http.StatusOK, map[string]any{"chunk": chunk})
}

// joinedMembers serves GET /rooms/{roomId}/joined_members with the faces the actor may see; the avatar is the selected
// avatar's locator through the one media codec, as in member events.
func (s *SyncRoutes) joinedMembers(w http.ResponseWriter, r *http.Request) {
	_, view, ok := s.loadRoomState(w, r)
	if !ok {
		return
	}
	joined := map[string]any{}
	for _, m := range view.Members.Members {
		if m.Membership != "join" {
			continue
		}
		face := map[string]any{}
		if p := view.Profiles[m.ActorID]; p.DisplayName != "" {
			face["display_name"] = p.DisplayName
		}
		if p := view.Profiles[m.ActorID]; p.AvatarLocatorID != nil {
			face["avatar_url"] = s.IDs.Media(*p.AvatarLocatorID)
		}
		joined[s.IDs.User(m.ActorID)] = face
	}
	WriteJSON(w, http.StatusOK, map[string]any{"joined": joined})
}

func (s *SyncRoutes) loadRoomState(w http.ResponseWriter, r *http.Request) (uuid.UUID, app.RoomStateView, bool) {
	sess, ok := s.session(w, r)
	if !ok {
		return uuid.Nil, app.RoomStateView{}, false
	}
	room, err := s.IDs.ParseRoom(PathParam(r, "roomId"))
	if err != nil {
		WriteError(w, refusal(sess, NotFound("room not found")))
		return uuid.Nil, app.RoomStateView{}, false
	}
	view, err := s.Sync.RoomState(r.Context(), sess.ActorID, room)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		WriteError(w, refusal(sess, NotFound("room not found")))
		return uuid.Nil, app.RoomStateView{}, false
	case errors.Is(err, domain.ErrForbidden):
		WriteError(w, refusal(sess, Forbidden("not a readable room")))
		return uuid.Nil, app.RoomStateView{}, false
	case err != nil:
		s.fail(w, "room state", err)
		return uuid.Nil, app.RoomStateView{}, false
	}
	return room, view, true
}
