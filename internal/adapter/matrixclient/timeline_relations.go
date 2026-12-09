package matrixclient

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/alkem-io/server-go/internal/app"
)

var relationWire = []struct{ relType, kind, eventType string }{
	{"m.annotation", "reaction", "m.reaction"},
	{"m.replace", "replace", "m.room.message"},
	{"m.thread", "thread", "m.room.message"},
}

func (s *SyncRoutes) roomRelations(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.session(w, r)
	if !ok {
		return
	}
	req, err := s.relationsRequest(r, sess)
	if err != nil {
		WriteError(w, err)
		return
	}
	q := r.URL.Query()
	scope := relatedScope{Actor: sess.ActorID, Room: req.Room, Event: req.Event,
		Selection: fmt.Sprintf("%t/%d/%s", req.Forward, req.Depth, strings.Join(req.Kinds, ","))}
	from := q.Get("from")
	req.From, err = s.relatedPosition(from, scope)
	if err != nil {
		// A thread jump sends the selected room context's start/end to the relation reader.
		req.From, _, err = s.Tokens.openRoomPosition(scope.Actor, scope.Room, from)
	}
	if err != nil {
		WriteError(w, InvalidParam("unknown pagination token"))
		return
	}
	page, err := s.ThreadReads.ReadConversationRelations(r.Context(), req)
	s.relatedResponse(w, sess, page, scope, from, req.Depth, err)
}

func (s *SyncRoutes) relationsRequest(r *http.Request, sess Session) (app.ConversationRelationRead, error) {
	room, err := s.IDs.ParseRoom(PathParam(r, "roomId"))
	if err != nil {
		return app.ConversationRelationRead{}, refusal(sess, NotFound("event not found"))
	}
	event, err := ParseEvent(PathParam(r, "eventId"))
	if err != nil {
		return app.ConversationRelationRead{}, refusal(sess, NotFound("event not found"))
	}
	req := app.ConversationRelationRead{Room: room, Event: event, Depth: 1,
		Kinds: relationKinds(PathParam(r, "relType"), PathParam(r, "eventType"))}
	q := r.URL.Query()
	if req.Forward, req.Limit, err = historyPaging(q); err != nil {
		return req, err
	}
	switch q.Get("recurse") {
	case "", "false":
	case "true":
		req.Depth = app.MaxRelationDepth
	default:
		return req, InvalidParam("recurse")
	}
	if q.Has("to") {
		return req, InvalidParam("to is not supported")
	}
	return req, nil
}

func relationKinds(relType, eventType string) []string {
	var kinds []string
	for _, wire := range relationWire {
		if (relType == "" || relType == wire.relType) && (eventType == "" || eventType == wire.eventType) {
			kinds = append(kinds, wire.kind)
		}
	}
	return kinds
}
