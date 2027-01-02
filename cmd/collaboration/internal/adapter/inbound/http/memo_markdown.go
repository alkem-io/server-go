package http

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service"
)

// MemoReadTimeout bounds the memo route independently of the public listener.
const MemoReadTimeout = 5 * time.Second

// NewMemoMarkdownRouter is mounted exclusively on the private listener. It
// receives only a saved reader; it has no room or user authorization dependency.
func NewMemoMarkdownRouter(read func(context.Context, model.DocumentID) (string, error)) *chi.Mux {
	router := chi.NewRouter()
	MountSavedText(router, "/internal/memos/{id}/markdown", "text/markdown; charset=utf-8", read)
	return router
}

func MountSavedText(router *chi.Mux, path, contentType string, read func(context.Context, model.DocumentID) (string, error)) {
	mountSavedRead(router, path, contentType, MemoReadTimeout, func(ctx context.Context, id model.DocumentID) ([]byte, error) {
		body, err := read(ctx, id)
		return []byte(body), err
	})
}

// MountCurrentReads serves, from each document's current content, a whiteboard as a one-page PDF and a memo as HTML on the private
// listener, with the memo route's answers and 422 for a memo over legacy's PDF budget.
func MountCurrentReads(router *chi.Mux, whiteboardPDF, memoHTML func(context.Context, model.DocumentID) ([]byte, error)) {
	mountSavedRead(router, "/internal/whiteboards/{id}/pdf", "application/pdf", 0, whiteboardPDF)
	mountSavedRead(router, "/internal/memos/{id}/html", "text/html; charset=utf-8", MemoReadTimeout, memoHTML)
}

// mountSavedRead answers one saved-content read, at most two at a time: 400 for an invalid id, 404 unknown, 502 saved content
// unavailable, 503 busy or failing, never the reader's detail.
func mountSavedRead(router *chi.Mux, pattern, contentType string, timeout time.Duration, read func(context.Context, model.DocumentID) ([]byte, error)) {
	slots := make(chan struct{}, 2)
	router.Get(pattern, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		id := chi.URLParam(r, "id")
		documentID, err := uuid.Parse(id)
		if len(id) != 36 || err != nil || documentID == uuid.Nil {
			ErrorResponse{Error: "invalid document ID"}.Render(w, http.StatusBadRequest)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			ErrorResponse{Error: "temporarily unavailable"}.Render(w, http.StatusServiceUnavailable)
			return
		}

		ctx := r.Context()
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		} else {
			// A read on its caller's deadline is not ended first by the private listener's write bound (a recorder has none to clear).
			_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
		}
		body, err := read(ctx, model.DocumentID(documentID.String()))
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		switch {
		case errors.Is(err, model.ErrNotFound):
			ErrorResponse{Error: "document not found"}.Render(w, http.StatusNotFound)
		case errors.Is(err, service.ErrWhiteboardPDF):
			ErrorResponse{Error: service.ErrWhiteboardPDF.Error()}.Render(w, http.StatusUnprocessableEntity)
		case errors.Is(err, service.ErrMemoTooLarge):
			ErrorResponse{Error: service.ErrMemoTooLarge.Error()}.Render(w, http.StatusUnprocessableEntity)
		case errors.Is(err, service.ErrSavedContent):
			ErrorResponse{Error: "saved content is unavailable"}.Render(w, http.StatusBadGateway)
		case err != nil:
			ErrorResponse{Error: "temporarily unavailable"}.Render(w, http.StatusServiceUnavailable)
		default:
			w.Header().Set("Content-Type", contentType)
			_, _ = w.Write(body)
		}
	})
}
