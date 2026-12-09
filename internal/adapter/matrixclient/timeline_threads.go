package matrixclient

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type ConversationThreadReader interface {
	ReadConversationThreads(context.Context, app.ConversationThreadRead) (app.ConversationEventPage, error)
	ReadConversationRelations(context.Context, app.ConversationRelationRead) (app.ConversationEventPage, error)
}

type relatedScope struct {
	Actor, Room, Event uuid.UUID
	Selection          string
}

type relatedCursor struct {
	Scope    relatedScope
	Position int64
}

const relatedToken = "related"

func (s *SyncRoutes) threadRoutes(r chi.Router) {
	if s.ThreadReads == nil {
		return
	}
	r.Get("/v1/rooms/{roomId}/threads", s.roomThreads)
	r.Get("/v1/rooms/{roomId}/relations/{eventId}", s.roomRelations)
	r.Get("/v1/rooms/{roomId}/relations/{eventId}/{relType}", s.roomRelations)
	r.Get("/v1/rooms/{roomId}/relations/{eventId}/{relType}/{eventType}", s.roomRelations)
}

func (s *SyncRoutes) relatedPosition(raw string, scope relatedScope) (*int64, error) {
	if raw == "" {
		return nil, nil
	}
	var token relatedCursor
	if err := s.Tokens.open(raw, relatedToken, &token); err != nil || token.Scope != scope || token.Position <= 0 {
		return nil, InvalidParam("unknown pagination token")
	}
	return &token.Position, nil
}

// roomThreads lists the roots of explicit threads, newest reply first.
func (s *SyncRoutes) roomThreads(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.session(w, r)
	if !ok {
		return
	}
	room, err := s.IDs.ParseRoom(PathParam(r, "roomId"))
	if err != nil {
		WriteError(w, NotFound("room not found"))
		return
	}
	q := r.URL.Query()
	include := q.Get("include")
	if include != "" && include != "all" && include != "participated" {
		WriteError(w, InvalidParam("include"))
		return
	}
	limit := 5
	if l := q.Get("limit"); l != "" {
		if limit, err = strconv.Atoi(l); err != nil || limit < 0 {
			WriteError(w, InvalidParam("limit"))
			return
		}
	}
	participated := include == "participated"
	scope := relatedScope{Actor: sess.ActorID, Room: room, Selection: strconv.FormatBool(participated)}
	before, err := s.relatedPosition(q.Get("from"), scope)
	if err != nil {
		WriteError(w, err)
		return
	}
	page, err := s.ThreadReads.ReadConversationThreads(r.Context(), app.ConversationThreadRead{
		Room: room, Before: before, Limit: limit, Participated: participated,
	})
	s.relatedResponse(w, sess, page, scope, "", 0, err)
}

func (s *SyncRoutes) relatedResponse(w http.ResponseWriter, sess Session, page app.ConversationEventPage,
	scope relatedScope, from string, depth int32, err error) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		WriteError(w, refusal(sess, NotFound("room or event not found")))
		return
	case errors.Is(err, domain.ErrForbidden):
		WriteError(w, refusal(sess, Forbidden("not a readable room")))
		return
	case err != nil:
		s.fail(w, "read conversation relations", err)
		return
	}
	render := eventRender{Envelopes: s.Envelopes, now: time.Now()}
	chunk := make([]any, 0, len(page.Events))
	for _, record := range page.Events {
		event, err := render.record(scope.Room, record)
		if err != nil {
			s.fail(w, "render conversation relations", err)
			return
		}
		chunk = append(chunk, event)
	}
	body := map[string]any{"chunk": chunk}
	if page.Next != 0 {
		next, err := s.Tokens.seal(relatedToken, relatedCursor{Scope: scope, Position: page.Next})
		if err != nil {
			s.fail(w, "seal relation page", err)
			return
		}
		body["next_batch"] = next
	}
	if from != "" {
		body["prev_batch"] = from
	}
	if depth > 1 {
		body["recursion_depth"] = depth
	}
	WriteJSON(w, http.StatusOK, body)
}
