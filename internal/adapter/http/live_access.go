package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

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

// liveAccessBatch is how many pairs one live-access call carries. The holders evaluation grows faster than the pair count
// (100 pairs take 0.2 s, 400 take 4.7 s, 1,000 take 41 s), so a snapshot is checked in calls that each stay short.
const liveAccessBatch = 100

// LiveAccess answers every requested pair, a batch at a time. A batch that fails leaves its pairs unchanged and the others
// are still checked; the error joins the failed batches, so the caller reports it and the change is tried again. The batches
// run one after another, never together: a long evaluation holds a core and an old snapshot on the shared database.
func (c *FileCoreClient) LiveAccess(ctx context.Context, request domain.LiveAccessRequest) (map[domain.LiveAccessPair]domain.LiveAccessLevel, error) {
	levels := make(map[domain.LiveAccessPair]domain.LiveAccessLevel, len(request.Pairs))
	for _, pair := range request.Pairs {
		levels[pair] = domain.AccessUnchanged
	}
	var failed error
	for pairs := range slices.Chunk(request.Pairs, liveAccessBatch) {
		if err := ctx.Err(); err != nil { // the remaining pairs stay unchanged and the change is tried again
			return levels, errors.Join(failed, err)
		}
		verdicts, err := c.liveAccessBatch(ctx, domain.LiveAccessRequest{Scope: request.Scope, Pairs: pairs})
		failed = errors.Join(failed, err)
		for _, verdict := range verdicts {
			levels[verdict.LiveAccessPair] = verdict.Level
		}
	}
	return levels, failed
}

func (c *FileCoreClient) liveAccessBatch(ctx context.Context, request domain.LiveAccessRequest) ([]domain.LiveAccessVerdict, error) {
	body, err := c.call(ctx, http.MethodPost, liveAccessPath, http.Header{}, request)
	if err != nil {
		return nil, err
	}
	var verdicts []domain.LiveAccessVerdict
	if err := json.Unmarshal(body, &verdicts); err != nil {
		return nil, err
	}
	return verdicts, nil
}
