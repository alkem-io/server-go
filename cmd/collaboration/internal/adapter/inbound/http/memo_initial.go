package http

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service"
)

func MountMemoInitialization(router *chi.Mux, publish func(uuid.UUID), refresh func(context.Context, uuid.UUID) error) {
	router.Post("/internal/memos/initial-state", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, service.PreviewSnapshotLimit))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		update, err := service.EncodeMemoMarkdown(r.Context(), string(body))
		switch {
		case errors.Is(err, service.ErrInitialMarkdown):
			w.WriteHeader(http.StatusBadRequest)
		case err != nil:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(update)
		}
	})
	router.Post("/internal/documents/{id}/missing-preview", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil || id == uuid.Nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		publish(id)
		w.WriteHeader(http.StatusAccepted)
	})
	router.Post("/internal/documents/{id}/refresh-preview", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil || id == uuid.Nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := refresh(r.Context(), id); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
