package http

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

func SecondFactorChange(observer *app.IdentityCaptureService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var hook struct {
			Identity uuid.UUID `json:"identity_id"`
		}
		trigger, err := uuid.Parse(r.Header.Get("Ory-Webhook-Trigger-ID"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil || json.Unmarshal(body, &hook) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ctx := app.WithServiceCaller(r.Context())
		err = observer.ObserveSecondFactor(ctx, hook.Identity, trigger, r.URL.Query().Get("method"), time.Now().UTC())
		switch {
		case errors.Is(err, domain.ErrInvalid):
			w.WriteHeader(http.StatusBadRequest)
		case err != nil:
			logging.Logger(ctx).Warn("Kratos factor change unavailable", zap.Error(err))
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}
}
