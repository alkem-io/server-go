package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

const liveAccessPath = "/internal/authz/live-access"

func LiveAccessRoute(actor uuid.UUID, check func(context.Context, app.LiveAccessRequest) ([]app.LiveAccessVerdict, error)) (string, http.HandlerFunc) {
	return liveAccessPath, func(w http.ResponseWriter, r *http.Request) {
		var request app.LiveAccessRequest
		if forwardsCredential(r) || json.NewDecoder(r.Body).Decode(&request) != nil || !request.Scope.Valid() {
			writeJSON(w, http.StatusBadRequest, app.FileCoreError{Code: "INVALID"})
			return
		}
		ctx := app.WithActor(r.Context(), app.ActorContext{Requester: actor, Effective: actor})
		verdicts, err := check(ctx, request)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, app.FileCoreError{Code: "UNAVAILABLE"})
			return
		}
		writeJSON(w, http.StatusOK, verdicts)
	}
}

func (c *FileCoreClient) LiveAccess(ctx context.Context, request app.LiveAccessRequest) (map[app.LiveAccessPair]app.LiveAccessLevel, error) {
	body, err := c.call(ctx, http.MethodPost, liveAccessPath, http.Header{}, request)
	if err != nil {
		return nil, err
	}
	var verdicts []app.LiveAccessVerdict
	if err := json.Unmarshal(body, &verdicts); err != nil {
		return nil, err
	}
	levels := make(map[app.LiveAccessPair]app.LiveAccessLevel, len(verdicts))
	for _, verdict := range verdicts {
		switch verdict.Level {
		case app.AccessNone, app.AccessRead, app.AccessEdit, app.AccessUnchanged:
			levels[verdict.LiveAccessPair] = verdict.Level
		default:
			return nil, fmt.Errorf("invalid live access level %q", verdict.Level)
		}
	}
	for _, pair := range request.Pairs {
		if _, ok := levels[pair]; !ok {
			return nil, fmt.Errorf("missing live access verdict")
		}
	}
	return levels, nil
}
