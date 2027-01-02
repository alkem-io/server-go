package http

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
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

// liveAccessBatch is how many pairs one live-access call carries. Core weighs a call's pairs in a few statements, so a
// call lasts about as long as it is large, and a snapshot is asked in calls that each end well within the client timeout.
const liveAccessBatch = 100

// comparePairs orders pairs by document, then actor.
func comparePairs(a, b domain.LiveAccessPair) int {
	return cmp.Or(bytes.Compare(a.Document[:], b.Document[:]), bytes.Compare(a.Actor[:], b.Actor[:]))
}

// LiveAccess answers every requested pair; a pair whose batch got no answer stays unchanged (LiveAccessEach).
func (c *FileCoreClient) LiveAccess(ctx context.Context, request domain.LiveAccessRequest) (map[domain.LiveAccessPair]domain.LiveAccessLevel, error) {
	levels := make(map[domain.LiveAccessPair]domain.LiveAccessLevel, len(request.Pairs))
	for _, pair := range request.Pairs {
		levels[pair] = domain.AccessUnchanged
	}
	err := c.LiveAccessEach(ctx, request, func(answered map[domain.LiveAccessPair]domain.LiveAccessLevel) { maps.Copy(levels, answered) })
	return levels, err
}

// LiveAccessEach asks the pairs a batch at a time and hands each batch's verdicts to answered as soon as the batch is
// answered, so a later batch that stalls holds back none of the earlier ones. The pairs go in document order, so the pairs
// of one document share a batch and Core weighs them in one statement. A batch Core answers with a failure leaves its
// pairs unanswered and the others are still asked. A batch Core does not answer at all, with no connection or before the
// caller's context ends, ends the asking: the next batch would wait as long for the same silence, so the pairs not yet
// asked stay unanswered too. The error joins the failed batches, so the caller reports it and the change is tried again.
// The client asks the next batch only after the one before has been answered or the caller's context has ended it.
func (c *FileCoreClient) LiveAccessEach(ctx context.Context, request domain.LiveAccessRequest, answered func(map[domain.LiveAccessPair]domain.LiveAccessLevel)) error {
	pairs := slices.Clone(request.Pairs)
	slices.SortFunc(pairs, comparePairs)
	var failed error
	for batch := range slices.Chunk(pairs, liveAccessBatch) {
		if err := ctx.Err(); err != nil { // the remaining pairs stay unanswered and the change is tried again
			return errors.Join(failed, err)
		}
		verdicts, err := c.liveAccessBatch(ctx, domain.LiveAccessRequest{Scope: request.Scope, Pairs: batch})
		failed = errors.Join(failed, err)
		if len(verdicts) != 0 {
			levels := make(map[domain.LiveAccessPair]domain.LiveAccessLevel, len(verdicts))
			for _, verdict := range verdicts {
				levels[verdict.LiveAccessPair] = verdict.Level
			}
			answered(levels)
		}
		var reply *app.FileCoreFailure
		if err != nil && !errors.As(err, &reply) {
			return failed
		}
	}
	return failed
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
