package matrixclient

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// defaultContextLimit is the CS API's /context default.
const defaultContextLimit = 10

func (s *SyncRoutes) serveContext(w http.ResponseWriter, r *http.Request, around bool,
	read func(context.Context, app.RoomContextRequest) (app.RoomContextPage, error)) {
	sess, ok := s.session(w, r)
	if !ok {
		return
	}
	req, err := s.contextRequest(r, sess, around)
	if err != nil {
		WriteError(w, err)
		return
	}
	page, err := read(r.Context(), req)
	switch {
	case errors.Is(err, domain.ErrForbidden), errors.Is(err, domain.ErrNotFound):
		WriteError(w, NotFound("event not found"))
		return
	case err != nil:
		s.fail(w, "room context", err)
		return
	}
	ev := eventRender{Envelopes: s.Envelopes, now: time.Now()}
	event, err := ev.timeline(req.Room, page.Event)
	if err != nil {
		s.fail(w, "room context render", err)
		return
	}
	if !around {
		WriteJSON(w, http.StatusOK, event)
		return
	}
	body, err := s.renderContext(ev, sess, req, page, event)
	if err != nil {
		s.fail(w, "room context render", err)
		return
	}
	WriteJSON(w, http.StatusOK, body)
}

func (s *SyncRoutes) contextRequest(r *http.Request, sess Session, around bool) (app.RoomContextRequest, error) {
	room, err := s.IDs.ParseRoom(PathParam(r, "roomId"))
	if err != nil {
		return app.RoomContextRequest{}, refusal(sess, NotFound("event not found"))
	}
	event, err := ParseEvent(PathParam(r, "eventId"))
	if err != nil {
		return app.RoomContextRequest{}, refusal(sess, NotFound("event not found"))
	}
	req := app.RoomContextRequest{Actor: sess.ActorID, Room: room, Event: event}
	if !around {
		return req, nil
	}
	req.Limit = defaultContextLimit
	if l := r.URL.Query().Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 0 {
			return req, InvalidParam("limit")
		}
		req.Limit = n
	}
	return req, nil
}

func (s *SyncRoutes) renderContext(ev eventRender, sess Session, req app.RoomContextRequest, page app.RoomContextPage, event map[string]any) (map[string]any, error) {
	render := func(views []app.MessageView) ([]any, error) {
		out := make([]any, 0, len(views))
		for _, v := range views {
			e, err := ev.timeline(req.Room, v)
			if err != nil {
				return nil, err
			}
			out = append(out, e)
		}
		return out, nil
	}
	before, err := render(page.Before)
	if err != nil {
		return nil, err
	}
	after, err := render(page.After)
	if err != nil {
		return nil, err
	}
	members, err := memberEvents(s.IDs, page.Members, page.Profiles)
	if err != nil {
		return nil, err
	}
	state := make([]any, 0, len(members))
	for _, m := range members {
		state = append(state, s.stateEvent(req.Room, ev.now, m, ev.now))
	}
	start, err := s.Tokens.SealBackfill(sess.ActorID, req.Room, page.Start)
	if err != nil {
		return nil, err
	}
	end, err := s.Tokens.SealBackfill(sess.ActorID, req.Room, page.End)
	if err != nil {
		return nil, err
	}
	return map[string]any{"event": event, "events_before": before, "events_after": after, "state": state,
		"start": start, "end": end}, nil
}
