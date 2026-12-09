package matrixclient

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type CoreMediaRoutes struct {
	Service         *app.MatrixMediaService
	IDs             MatrixIDs
	Logger          *zap.Logger
	MaxRequestBytes int64
}

func (h CoreMediaRoutes) Mount(r chi.Router, auth func(http.Handler) http.Handler) {
	r.Route("/internal/matrix/media", func(r chi.Router) {
		r.Use(auth, requireMediaActor)
		r.Post("/read", h.read)
		r.Post("/admit", h.admit)
		r.Post("/complete", h.complete)
		r.Post("/config", h.config)
	})
}

func requireMediaActor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !app.ActorFrom(r.Context()).Authentication.Authenticated {
			WriteError(w, MissingToken())
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h CoreMediaRoutes) read(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Server string `json:"server_name"`
		ID     string `json:"media_id"`
	}
	if !h.decode(w, r, &input, "server_name", "media_id") {
		return
	}
	locator, err := h.IDs.ParseMedia(mediaURI(input.Server, input.ID))
	if err != nil {
		WriteError(w, NotFound("media not found"))
		return
	}
	result, err := h.Service.Read(r.Context(), locator)
	h.result(w, result, err)
}

func (h CoreMediaRoutes) admit(w http.ResponseWriter, r *http.Request) {
	var input struct {
		MIME string `json:"mime"`
		Size int64  `json:"size"`
	}
	if !h.decode(w, r, &input, "mime", "size") {
		return
	}
	result, err := h.Service.Request(r.Context(), input.MIME, input.Size)
	h.result(w, result, err)
}

func (h CoreMediaRoutes) complete(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Token string    `json:"intent"`
		File  uuid.UUID `json:"file_id"`
	}
	if !h.decode(w, r, &input, "intent", "file_id") {
		return
	}
	result, err := h.Service.Complete(r.Context(), input.Token, input.File, h.IDs.Media)
	h.result(w, result, err)
}

func (h CoreMediaRoutes) config(w http.ResponseWriter, r *http.Request) {
	limits, err := h.Service.Limits(r.Context())
	h.result(w, app.MatrixMediaConfig{MaxUploadBytes: limits.MaxSize}, err)
}

func (h CoreMediaRoutes) decode(w http.ResponseWriter, r *http.Request, target any, fields ...string) bool {
	raw, err := readSendBody(w, r, h.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return false
	}
	_, err = app.DecodeStrictJSON(raw, target, fields...)
	if err != nil {
		WriteError(w, BadJSON("invalid media request"))
	}
	return err == nil
}

func (h CoreMediaRoutes) result(w http.ResponseWriter, value any, err error) {
	switch {
	case err == nil:
		WriteJSON(w, http.StatusOK, value)
	case errors.Is(err, app.ErrInvalidUploadToken):
		WriteError(w, Forbidden("invalid upload intent"))
	case errors.Is(err, app.ErrDelegationUnsupported):
		WriteError(w, Forbidden("delegated media uploads are not supported"))
	case errors.Is(err, app.ErrFileSize):
		WriteError(w, &Error{Status: http.StatusRequestEntityTooLarge, Code: "M_TOO_LARGE", Message: "file exceeds upload limit"})
	default:
		if !errors.Is(err, domain.ErrInvalid) && !errors.Is(err, domain.ErrNotFound) && !errors.Is(err, domain.ErrForbidden) {
			h.Logger.Error("Matrix media Core request failed", zap.Error(err))
		}
		WriteError(w, err)
	}
}
