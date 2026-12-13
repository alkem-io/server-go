package http

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// oidcProviderHandlers serve native client registration and Matrix discovery.
type oidcProviderHandlers struct {
	svc           *app.OIDCProvider
	logger        *zap.Logger
	matrixAccount string
}

const maxRegistrationBytes = 64 << 10

func (h *oidcProviderHandlers) register(w http.ResponseWriter, r *http.Request) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRegistrationBytes))
	decoder.DisallowUnknownFields()
	var in *app.ClientRegistration
	if err := decoder.Decode(&in); err != nil || in == nil {
		writeError(w, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	out, err := h.svc.Register(r.Context(), in)
	switch {
	case err == nil:
		writeJSON(w, http.StatusCreated, out)
	case errors.Is(err, app.ErrNotAdmitted):
		writeError(w, http.StatusBadRequest, "invalid_client_metadata")
	case errors.Is(err, domain.ErrConflict):
		h.logger.Error("oidc registration client differs from its declaration", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "server_error")
	default:
		h.logger.Error("oidc registration unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
	}
}

func (h *oidcProviderHandlers) authMetadata(w http.ResponseWriter, r *http.Request) {
	metadata, err := h.svc.AuthMetadata(r.Context())
	if err != nil {
		h.logger.Error("matrix OIDC metadata unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	if h.matrixAccount != "" {
		metadata["account_management_uri"] = h.matrixAccount
		metadata["account_management_actions_supported"] = []string{matrixDeviceListAction, matrixDeviceViewAction, matrixDeviceDeleteAction}
	}
	writeJSON(w, http.StatusOK, metadata)
}
