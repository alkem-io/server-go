package http

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

const liveAccessPath = "/internal/authz/live-access"

func LiveAccessRoute(actor uuid.UUID, check func(context.Context, domain.LiveAccessRequest) ([]domain.LiveAccessVerdict, error)) (string, http.HandlerFunc) {
	return liveAccessPath, func(w http.ResponseWriter, r *http.Request) {
		var request domain.LiveAccessRequest
		if forwardsCredential(r) || json.NewDecoder(r.Body).Decode(&request) != nil || !request.Scope.Valid() {
			writeJSON(w, http.StatusBadRequest, app.FileCoreError{Code: "INVALID"})
			return
		}
		ctx := app.WithActor(r.Context(), app.ActorContext{Requester: actor, Effective: actor})
		verdicts, err := check(ctx, request)
		if err != nil {
			app.RequestLogger(ctx).Error("live access check failed", zap.String("scope", request.Scope.Kind),
				zap.Int("pairs", len(request.Pairs)), zap.Error(err))
			writeJSON(w, http.StatusServiceUnavailable, app.FileCoreError{Code: "UNAVAILABLE"})
			return
		}
		writeJSON(w, http.StatusOK, verdicts)
	}
}

func (c *FileCoreClient) LiveAccess(ctx context.Context, request domain.LiveAccessRequest) (map[domain.LiveAccessPair]domain.LiveAccessLevel, error) {
	body, err := c.call(ctx, http.MethodPost, liveAccessPath, http.Header{}, request)
	if err != nil {
		return nil, err
	}
	var verdicts []domain.LiveAccessVerdict
	if err := json.Unmarshal(body, &verdicts); err != nil {
		return nil, err
	}
	levels := make(map[domain.LiveAccessPair]domain.LiveAccessLevel, len(verdicts))
	for _, verdict := range verdicts {
		levels[verdict.LiveAccessPair] = verdict.Level
	}
	return levels, nil
}
