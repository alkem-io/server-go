package matrixclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

type MessageStateWriter interface {
	QueueState(context.Context, []app.MessageWrite) ([]app.MessageWriteResult, error)
}

var _ MessageStateWriter = (*app.NativeMessageService)(nil)

var receiptTypes = [...]string{"m.fully_read", "m.read", "m.read.private"}

type StateHandler struct {
	Messages        MessageStateWriter
	IDs             MatrixIDs
	Logger          *zap.Logger
	ReceiptKinds    map[string]uuid.UUID
	Typing          *app.NativeTypingService
	MaxRequestBytes int64
}

func (h *StateHandler) ReadMarkerRoutes(r chi.Router) {
	r.Post("/v3/rooms/{roomId}/receipt/{receiptType}/{eventId}", h.receipt)
	r.Post("/v3/rooms/{roomId}/read_markers", h.readMarkers)
}

func verifiedRoom(r *http.Request, ids MatrixIDs) (context.Context, Session, uuid.UUID, error) {
	ctx, session, err := verifiedWriteContext(r.Context())
	if err != nil {
		return nil, Session{}, uuid.Nil, err
	}
	room, err := ids.ParseRoom(PathParam(r, "roomId"))
	if err != nil || room == uuid.Nil {
		return nil, Session{}, uuid.Nil, InvalidParam("invalid room id")
	}
	return ctx, session, room, nil
}

func (h *StateHandler) receipt(w http.ResponseWriter, r *http.Request) {
	ctx, _, room, err := verifiedRoom(r, h.IDs)
	if err != nil {
		WriteError(w, err)
		return
	}
	typ := PathParam(r, "receiptType")
	if !slices.Contains(receiptTypes[:], typ) {
		WriteError(w, InvalidParam("unsupported receipt type"))
		return
	}
	body, err := readSendBody(w, r, h.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	var content struct {
		ThreadID *string `json:"thread_id"`
	}
	fields, err := app.DecodeStrictJSON(body, &content, "thread_id")
	if err != nil || string(fields["thread_id"]) == "null" {
		WriteError(w, BadJSON("invalid receipt content"))
		return
	}
	// m.fully_read is the read marker, not a threaded receipt: Synapse refuses a thread_id with it and stores it
	// as read_markers does (element-hq/synapse cb05963f, synapse/rest/client/receipts.py:108-113 and 127-133).
	if typ == "m.fully_read" && content.ThreadID != nil {
		WriteError(w, InvalidParam("thread_id is not compatible with m.fully_read receipts"))
		return
	}
	category, err := h.receiptCategory(content.ThreadID)
	if err != nil {
		WriteError(w, err)
		return
	}
	write, err := h.markerWrite(room, typ, PathParam(r, "eventId"), category)
	if err != nil {
		WriteError(w, err)
		return
	}
	_, err = h.Messages.QueueState(ctx, []app.MessageWrite{write})
	h.answer(w, ctx, err)
}

func (h *StateHandler) receiptCategory(thread *string) (string, error) {
	if thread == nil {
		return "unthreaded", nil
	}
	if *thread == "main" {
		return "main", nil
	}
	id, err := ParseEvent(*thread)
	if err != nil {
		return "", InvalidParam("invalid receipt thread")
	}
	return "root:" + id.String(), nil
}

func (h *StateHandler) readMarkers(w http.ResponseWriter, r *http.Request) {
	ctx, _, room, err := verifiedRoom(r, h.IDs)
	if err != nil {
		WriteError(w, err)
		return
	}
	body, err := readSendBody(w, r, h.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	content := map[string]string{}
	if _, err := app.DecodeStrictJSON(body, &content, "m.fully_read", "m.read", "m.read.private"); err != nil {
		WriteError(w, BadJSON("invalid read markers"))
		return
	}
	writes := make([]app.MessageWrite, 0, len(content))
	for _, typ := range receiptTypes {
		event, present := content[typ]
		if !present {
			continue
		}
		write, err := h.markerWrite(room, typ, event, "unthreaded")
		if err != nil {
			WriteError(w, err)
			return
		}
		writes = append(writes, write)
	}
	if len(writes) > 0 {
		_, err = h.Messages.QueueState(ctx, writes)
	}
	h.answer(w, ctx, err)
}

func (h *StateHandler) markerWrite(room uuid.UUID, typ, event, category string) (app.MessageWrite, error) {
	kindID := h.ReceiptKinds[typ]
	target, err := ParseEvent(event)
	if err != nil {
		return app.MessageWrite{}, InvalidParam("invalid receipt target")
	}
	value := map[string]any{"refs": map[string][]uuid.UUID{"actors": {}, "subjects": {}}}
	if typ != "m.fully_read" {
		value["category"] = category
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return app.MessageWrite{}, fmt.Errorf("encode receipt: %w", err)
	}
	return app.MessageWrite{ScopeID: room, KindID: kindID, RelationID: &target, Payload: payload}, nil
}

func (h *StateHandler) answer(w http.ResponseWriter, ctx context.Context, err error) {
	if err != nil {
		WriteError(w, messageError(ctx, h.Logger, err))
		return
	}
	WriteJSON(w, http.StatusOK, struct{}{})
}
