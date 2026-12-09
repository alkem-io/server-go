package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service"
	"github.com/alkem-io/server-go/internal/logging"
)

func MountWhiteboardEdit(router *chi.Mux, manager *service.Manager) {
	router.Get("/internal/whiteboards/{id}/scene", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil || id == uuid.Nil {
			ErrorResponse{Error: "invalid whiteboard id"}.Render(w, http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 11*time.Second)
		defer cancel()
		scene, outcome := manager.ReadWhiteboardScene(ctx, id)
		switch outcome {
		case "":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(scene)
		case "forbidden":
			ErrorResponse{Error: "whiteboard unavailable"}.Render(w, http.StatusNotFound)
		default:
			ErrorResponse{Error: "whiteboard unavailable"}.Render(w, http.StatusServiceUnavailable)
		}
	})
	router.Post("/internal/whiteboards/{id}/edit", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		var edit service.WhiteboardEdit
		decoder := json.NewDecoder(r.Body)
		if err != nil || id == uuid.Nil || decoder.Decode(&edit) != nil || decoder.Decode(new(any)) != io.EOF ||
			edit.Actor == uuid.Nil || (len(edit.Operations) == 0) == (edit.Import == nil) {
			ErrorResponse{Error: "invalid whiteboard edit"}.Render(w, http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 11*time.Second)
		defer cancel()
		result := manager.EditWhiteboard(ctx, id, edit)
		if result.Outcome != service.WhiteboardEditSuccess {
			logging.ErrorID(w, "WHITEBOARD_EDIT_FAILED")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
}
