package matrixclient

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// defaultMessagesLimit is the CS API's /messages default.
const defaultMessagesLimit = 10

// roomMessages pages a room's timeline (GET /rooms/{roomId}/messages). from is a backfill token of this actor and
// room; a room without current READ
// is refused separately from an unknown room for authenticated readers.
func (s *SyncRoutes) roomMessages(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.session(w, r)
	if !ok {
		return
	}
	req, err := s.messagesRequest(r, sess)
	if err != nil {
		WriteError(w, err)
		return
	}
	page, err := s.Sync.RoomMessages(r.Context(), req)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		WriteError(w, refusal(sess, NotFound("room not found")))
		return
	case errors.Is(err, domain.ErrForbidden):
		WriteError(w, refusal(sess, Forbidden("not a readable room")))
		return
	case err != nil:
		s.fail(w, "room messages", err)
		return
	}
	ev := eventRender{Envelopes: s.Envelopes, now: time.Now()}
	chunk := make([]any, 0, len(page.Events))
	for _, v := range page.Events {
		e, err := ev.timeline(req.Room, v)
		if err != nil {
			s.fail(w, "room messages render", err)
			return
		}
		chunk = append(chunk, e)
	}
	members, err := memberEvents(s.IDs, page.Members, page.Profiles)
	if err != nil {
		s.fail(w, "room members render", err)
		return
	}
	state := make([]any, 0, len(members))
	for _, m := range members {
		state = append(state, s.stateEvent(req.Room, ev.now, m, ev.now))
	}
	body := map[string]any{"chunk": chunk, "state": state, "start": r.URL.Query().Get("from")}
	if page.Next != "" {
		next, err := s.Tokens.SealBackfill(sess.ActorID, req.Room, page.Next)
		if err != nil {
			s.fail(w, "seal room messages cursor", err)
			return
		}
		body["end"] = next
	}
	WriteJSON(w, http.StatusOK, body)
}

func (s *SyncRoutes) messagesRequest(r *http.Request, sess Session) (app.RoomMessagesRequest, error) {
	room, err := s.IDs.ParseRoom(PathParam(r, "roomId"))
	if err != nil {
		return app.RoomMessagesRequest{}, refusal(sess, NotFound("room not found"))
	}
	q := r.URL.Query()
	req := app.RoomMessagesRequest{Actor: sess.ActorID, Room: room}
	if req.Forward, req.Limit, err = historyPaging(q); err != nil {
		return req, err
	}
	from := q.Get("from")
	if from == "" {
		return req, nil
	}
	cursor, err := s.Tokens.OpenBackfill(sess.ActorID, room, from)
	if err != nil {
		return req, InvalidParam("from token does not belong to this session or room")
	}
	req.Cursor = cursor
	return req, nil
}

// historyPaging is the direction and page size a history route pages with: backwards by default, the CS API's
// default limit when none is given.
func historyPaging(q url.Values) (forward bool, limit int, err error) {
	switch q.Get("dir") {
	case "", "b":
	case "f":
		forward = true
	default:
		return false, 0, InvalidParam("dir")
	}
	limit = defaultMessagesLimit
	if l := q.Get("limit"); l != "" {
		if limit, err = strconv.Atoi(l); err != nil || limit < 0 {
			return false, 0, InvalidParam("limit")
		}
	}
	return forward, limit, nil
}
