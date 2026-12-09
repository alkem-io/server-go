package http

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

func VCInvocationInput(service app.VCInvocations) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		invocation, invocationErr := uuid.Parse(chi.URLParam(r, "invocation"))
		message, messageErr := uuid.Parse(r.URL.Query().Get("message_id"))
		if invocationErr != nil || messageErr != nil || invocation == uuid.Nil || message == uuid.Nil {
			http.Error(w, "invalid invocation reference", http.StatusBadRequest)
			return
		}
		input, err := service.Input(r.Context(), app.VCInvocationRef{InvocationID: invocation, MessageID: message})
		if errors.Is(err, domain.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			logging.Logger(r.Context()).Warn("VC invocation input unavailable", zap.Stringer("invocationId", invocation), logging.ErrorDetails(err))
			http.Error(w, "invocation input unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(input)
	}
}
