package matrixclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type CallEvents interface {
	WriteCallEvent(context.Context, app.CallEvent) (uuid.UUID, error)
	QueueCallLeave(context.Context, app.DelayedCallLeave) (uuid.UUID, error)
	UpdateCallLeave(context.Context, uuid.UUID, string, string) error
}

type CallRoutes struct {
	Events          CallEvents
	IDs             MatrixIDs
	MaxRequestBytes int64
}

func (h CallRoutes) Mount(r chi.Router, matrixRTC bool) {
	if matrixRTC {
		r.Put("/v3/rooms/{roomId}/state/"+app.MatrixCallMember+"/{stateKey}", func(w http.ResponseWriter, r *http.Request) {
			h.writeEvent(w, r, app.MatrixCallMember)
		})
		r.Route("/unstable/org.matrix.msc4140", func(r chi.Router) {
			r.Put("/rooms/{roomId}/delayed_event/"+app.MatrixCallMember+"/{txnId}", h.schedule)
			r.Post("/delayed_events/{delayId}/{action}", h.update)
			r.Post("/delayed_events/{delayId}", h.update)
		})
	}
	r.Put("/v3/rooms/{roomId}/send/{eventType}/{txnId}", func(w http.ResponseWriter, r *http.Request) {
		eventType := PathParam(r, "eventType")
		if !app.IsMatrixCallSignal(eventType) {
			unrecognized(http.StatusNotFound).ServeHTTP(w, r)
			return
		}
		h.writeEvent(w, r, eventType)
	})
}

func (h CallRoutes) readEvent(w http.ResponseWriter, r *http.Request) (context.Context, Session, app.CallEvent, error) {
	ctx, session, room, err := verifiedRoom(r, h.IDs)
	if err != nil {
		return nil, Session{}, app.CallEvent{}, err
	}
	body, err := readSendBody(w, r, h.MaxRequestBytes)
	return ctx, session, app.CallEvent{Room: room, Content: body, Txn: PathParam(r, "txnId")}, err
}

func (h CallRoutes) writeEvent(w http.ResponseWriter, r *http.Request, eventType string) {
	ctx, session, event, err := h.readEvent(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(event.Content, &fields); err != nil || fields == nil {
		WriteError(w, BadJSON("call event content must be an object"))
		return
	}
	if event.Mentions, err = decodeMentions(h.IDs, fields["m.mentions"]); err != nil { // a ring's mentions name whom it rings
		WriteError(w, err)
		return
	}
	event.Type = eventType
	if key := PathParam(r, "stateKey"); key != "" {
		if !h.ownsStateKey(session, key) {
			WriteError(w, Forbidden("call state belongs to the authenticated device"))
			return
		}
		event.StateKey = &key
	}
	if delay := r.URL.Query().Get("org.matrix.msc4140.delay"); delay != "" {
		h.delay(w, ctx, event, session.DeviceID, delay, len(fields) == 0)
		return
	}
	id, err := h.Events.WriteCallEvent(ctx, event)
	callReply(w, err, "event_id", Event(id))
}

func (h CallRoutes) ownsStateKey(session Session, key string) bool {
	user := h.IDs.User(session.ActorID)
	slot := user + "_" + session.DeviceID + "_m.call"
	return key == user || key == slot || key == "_"+slot
}

func (h CallRoutes) schedule(w http.ResponseWriter, r *http.Request) {
	ctx, session, event, err := h.readEvent(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	var input struct {
		Delay    int64                      `json:"delay_ms"`
		StateKey string                     `json:"state_key"`
		Content  map[string]json.RawMessage `json:"content"`
	}
	if _, err := app.DecodeStrictJSON(event.Content, &input, "delay_ms", "state_key", "content"); err != nil ||
		input.Content == nil || len(input.Content) != 0 || input.Delay <= 0 || input.Delay > (24*time.Hour).Milliseconds() {
		WriteError(w, BadJSON("only an empty call member event can be delayed for up to 24 hours"))
		return
	}
	if !h.ownsStateKey(session, input.StateKey) {
		WriteError(w, Forbidden("call state belongs to the authenticated device"))
		return
	}
	id, err := h.Events.QueueCallLeave(ctx, app.DelayedCallLeave{
		Room: event.Room, StateKey: input.StateKey, Device: session.DeviceID, Delay: input.Delay, Txn: event.Txn,
	})
	callReply(w, err, "delay_id", id.String())
}

func (h CallRoutes) delay(w http.ResponseWriter, ctx context.Context, event app.CallEvent, device, delay string, empty bool) {
	millis, err := strconv.ParseInt(delay, 10, 64)
	if err != nil || millis < 0 || millis > (24*time.Hour).Milliseconds() || event.StateKey == nil || !empty {
		WriteError(w, InvalidParam("only an empty call member event can be delayed for up to 24 hours"))
		return
	}
	id, err := h.Events.QueueCallLeave(ctx, app.DelayedCallLeave{Room: event.Room, StateKey: *event.StateKey, Device: device, Delay: millis})
	callReply(w, err, "delay_id", id.String())
}

func (h CallRoutes) update(w http.ResponseWriter, r *http.Request) {
	ctx, session, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	id, err := uuid.Parse(PathParam(r, "delayId"))
	if err != nil {
		WriteError(w, NotFound("unknown delayed event"))
		return
	}
	action := PathParam(r, "action")
	if action == "" {
		raw, err := readSendBody(w, r, h.MaxRequestBytes)
		if err != nil {
			WriteError(w, err)
			return
		}
		var request struct {
			Action string `json:"action"`
		}
		if _, err := app.DecodeStrictJSON(raw, &request, "action"); err != nil {
			WriteError(w, BadJSON("invalid delayed event update"))
			return
		}
		action = request.Action
	}
	switch action {
	case "restart", "send", "cancel":
		callReply(w, h.Events.UpdateCallLeave(ctx, id, session.DeviceID, action), "", "")
	default:
		WriteError(w, InvalidParam("unknown delayed event action"))
	}
}

func callReply(w http.ResponseWriter, err error, key, value string) {
	switch {
	case errors.Is(err, domain.ErrForbidden):
		WriteError(w, Forbidden("call event refused"))
	case errors.Is(err, domain.ErrNotFound):
		WriteError(w, NotFound("unknown delayed event"))
	case errors.Is(err, domain.ErrConflict):
		WriteError(w, InvalidParam("transaction id already used"))
	case err != nil:
		WriteError(w, err)
	default:
		result := map[string]string{}
		if key != "" {
			result[key] = value
		}
		WriteJSON(w, http.StatusOK, result)
	}
}
