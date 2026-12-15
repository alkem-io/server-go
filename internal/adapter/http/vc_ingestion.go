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

func VCIngestionInput(service app.VCIngestions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		invocation, invocationErr := uuid.Parse(chi.URLParam(r, "invocation"))
		agent, agentErr := uuid.Parse(r.URL.Query().Get("agent_id"))
		if invocationErr != nil || agentErr != nil || invocation == uuid.Nil || agent == uuid.Nil {
			http.Error(w, "invalid ingestion reference", http.StatusBadRequest)
			return
		}
		input, err := service.Input(r.Context(), app.VCIngestionRef{InvocationID: invocation, AgentID: agent})
		if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrForbidden) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			logging.Logger(r.Context()).Warn("VC ingestion input unavailable", zap.Stringer("invocationId", invocation), logging.ErrorDetails(err))
			http.Error(w, "ingestion input unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(input)
	}
}
