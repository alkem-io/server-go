package matrixclient

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

type ConversationLeaver interface {
	Leave(context.Context, uuid.UUID) error
}

var _ ConversationLeaver = (*app.NativeConversationLeaveService)(nil)

type LeaveRoomHandler struct {
	Conversations   ConversationLeaver
	IDs             MatrixIDs
	Logger          *zap.Logger
	MaxRequestBytes int64
}

func (h *LeaveRoomHandler) Routes(r chi.Router) {
	r.Post("/v3/rooms/{roomId}/leave", h.leaveRoom)
}

func (h *LeaveRoomHandler) leaveRoom(w http.ResponseWriter, r *http.Request) {
	ctx, _, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	room, err := h.IDs.ParseRoom(PathParam(r, "roomId"))
	if err != nil || room == uuid.Nil {
		WriteError(w, InvalidParam("invalid room id"))
		return
	}
	body, err := readSendBody(w, r, h.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	var request struct {
		Reason string `json:"reason"`
	}
	if fields, err := app.DecodeStrictJSON(body, &request, "reason"); err != nil || string(fields["reason"]) == "null" {
		WriteError(w, BadJSON("invalid leave request"))
		return
	}
	if err := h.Conversations.Leave(ctx, room); err != nil {
		WriteError(w, messageError(ctx, h.Logger, err))
		return
	}
	WriteJSON(w, http.StatusOK, struct{}{})
}
