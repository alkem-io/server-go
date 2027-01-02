package matrixclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type MessageSender interface {
	Send(context.Context, app.SendMessageInput) (app.MessageWriteResult, error)
	Edit(context.Context, app.EditMessageInput) (app.MessageWriteResult, error)
	AddReaction(context.Context, app.AddReactionInput) (app.MessageWriteResult, error)
	Redact(context.Context, app.RedactMessageInput) (app.MessageWriteResult, error)
}

var _ MessageSender = (*app.NativeMessageService)(nil)

type SendHandler struct {
	Messages        MessageSender
	IDs             MatrixIDs
	Logger          *zap.Logger
	MaxRequestBytes int64
}

func (h *SendHandler) ConversationMessageRoutes(r chi.Router) {
	r.Put("/v3/rooms/{roomId}/send/{eventType:m[.]room[.]message|m[.]reaction}/{txnId}", h.send)
	r.Put("/v3/rooms/{roomId}/redact/{eventId}/{txnId}", h.redact)
}

func (h *SendHandler) writeContext(r *http.Request) (context.Context, uuid.UUID, error) {
	ctx, _, err := verifiedWriteContext(r.Context())
	if err != nil {
		return nil, uuid.Nil, err
	}
	room, err := h.IDs.ParseRoom(PathParam(r, "roomId"))
	if err != nil || room == uuid.Nil || PathParam(r, "txnId") == "" {
		return nil, uuid.Nil, InvalidParam("invalid room or transaction id")
	}
	return ctx, room, nil
}

func (h *SendHandler) send(w http.ResponseWriter, r *http.Request) {
	ctx, room, err := h.writeContext(r)
	if err != nil {
		WriteError(w, err)
		return
	}
	body, err := readSendBody(w, r, h.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	result, err := h.sendEvent(ctx, room, PathParam(r, "eventType"), PathParam(r, "txnId"), body)
	h.respond(w, ctx, result, err)
}

func (h *SendHandler) redact(w http.ResponseWriter, r *http.Request) {
	ctx, room, err := h.writeContext(r)
	if err != nil {
		WriteError(w, err)
		return
	}
	target, err := ParseEvent(PathParam(r, "eventId"))
	if err != nil {
		WriteError(w, InvalidParam("invalid event id"))
		return
	}
	body, err := readSendBody(w, r, h.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	var content struct {
		Reason string `json:"reason"`
	}
	if _, err := app.DecodeStrictJSON(body, &content, "reason"); err != nil {
		WriteError(w, BadJSON("invalid redaction content"))
		return
	}
	result, err := h.Messages.Redact(ctx, app.RedactMessageInput{RoomID: room, MessageID: target, Reason: content.Reason, TransactionID: PathParam(r, "txnId")})
	h.respond(w, ctx, result, err)
}

func readSendBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		size := fmt.Sprintf("more than %d", maxBytes)
		if r.ContentLength > maxBytes {
			size = strconv.FormatInt(r.ContentLength, 10)
		}
		return nil, &Error{Status: http.StatusRequestEntityTooLarge, Code: "M_TOO_LARGE",
			Message: fmt.Sprintf("request body is %s bytes, maximum is %d (MATRIX_MAX_REQUEST_BYTES)", size, maxBytes)}
	}
	if err != nil {
		return nil, BadJSON("cannot read event content")
	}
	return body, nil
}

func (h *SendHandler) respond(w http.ResponseWriter, ctx context.Context, result app.MessageWriteResult, err error) {
	if err == nil {
		if result.RecordID == nil || *result.RecordID == uuid.Nil {
			WriteError(w, Unavailable(authRetryAfter))
			return
		}
		WriteJSON(w, http.StatusOK, map[string]string{"event_id": Event(*result.RecordID)})
		return
	}
	WriteError(w, messageError(ctx, h.Logger, err))
}

func messageError(ctx context.Context, logger *zap.Logger, err error) error {
	if invalidDeviceBinding(err) {
		return UnknownToken(false)
	}
	var tooLarge *app.NativeEventTooLarge
	if errors.As(err, &tooLarge) {
		return &Error{Status: http.StatusRequestEntityTooLarge, Code: "M_TOO_LARGE", Message: tooLarge.Error()}
	}
	switch {
	case errors.Is(err, app.ErrFileQuota):
		return InvalidParam(app.ErrFileQuota.Error())
	case errors.Is(err, app.ErrDuplicateReaction):
		return &Error{Status: http.StatusBadRequest, Code: "M_DUPLICATE_ANNOTATION", Message: "Can't send same reaction twice"}
	case errors.Is(err, domain.ErrConflict):
		err = InvalidParam("transaction id conflicts with its original request")
	case errors.Is(err, domain.ErrKindUnbound):
		err = Unavailable(authRetryAfter)
	}
	var response *Error
	if !errors.As(err, &response) && !errors.Is(err, domain.ErrForbidden) && !errors.Is(err, domain.ErrNotFound) && !errors.Is(err, domain.ErrInvalid) {
		logger.Error("matrix message write failed", zap.String("requestID", middleware.GetReqID(ctx)), zap.String("actorID", app.ActorFrom(ctx).Effective.String()), zap.Error(err))
	}
	return err
}

func invalidDeviceBinding(err error) bool {
	var state interface{ SQLState() string }
	return errors.As(err, &state) && state.SQLState() == "AKX06"
}
