package matrixclient

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

func (h *StateHandler) TypingRoutes(r chi.Router) {
	r.Put("/v3/rooms/{roomId}/typing/{userId}", h.typing)
}

func (h *StateHandler) typing(w http.ResponseWriter, r *http.Request) {
	ctx, _, err := h.ownerContext(r)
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
	var content struct {
		Typing  *bool  `json:"typing"`
		Timeout *int64 `json:"timeout"`
	}
	fields, err := app.DecodeStrictJSON(body, &content, "typing", "timeout")
	if err != nil || content.Typing == nil || string(fields["timeout"]) == "null" {
		WriteError(w, BadJSON("invalid typing content"))
		return
	}
	err = h.Typing.SetTyping(ctx, app.SetTypingInput{RoomID: room, Typing: *content.Typing, TimeoutMillis: content.Timeout})
	h.answer(w, ctx, err)
}
