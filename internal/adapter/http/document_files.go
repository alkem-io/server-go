package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// AuthzCheckRoutes serves /internal/authz/file {file, occurrence?, actor}. The trusted caller supplies the actor
// already admitted at the gateway or by the document session.
func AuthzCheckRoutes(r chi.Router, files *app.FileAccessService, requestContext func(http.Handler) http.Handler) {
	r.With(requestContext).Post("/internal/authz/file", func(w http.ResponseWriter, r *http.Request) {
		var request app.FileAuthzCheckRequest
		if !decodeAuthzCheck(w, r, &request) {
			return
		}
		if request.Actor == nil || *request.Actor == uuid.Nil || forwardsCredential(r) {
			writeJSON(w, http.StatusBadRequest, app.FileCoreError{Code: "INVALID"})
			return
		}
		var occurrence app.FileAccessRequest
		if request.Occurrence != nil {
			occurrence = *request.Occurrence
		}
		actor := *request.Actor
		stated := app.ActorContext{Requester: actor, Effective: actor, Anonymous: actor == entity.AnonymousActorID}
		result, err := files.Check(app.WithActor(r.Context(), stated), actor, request.File, occurrence)
		answerAuthzCheck(w, result.Allowed, err)
	})
}

// EntityCheckRoutes serves /internal/authz/entity {entity, privilege, actor}: the ordinary verdict for the stated actor, which is
// required; the route takes no forwarded credential (callers state the actor: WOPI and the collaboration binary's
// authzeval adapter through FileCoreClient).
func EntityCheckRoutes(r chi.Router, entities *app.EntityAuthzCheckService) {
	r.Post("/internal/authz/entity", func(w http.ResponseWriter, r *http.Request) {
		var request app.EntityAuthzCheckRequest
		if !decodeAuthzCheck(w, r, &request) {
			return
		}
		if forwardsCredential(r) {
			writeJSON(w, http.StatusBadRequest, app.FileCoreError{Code: "INVALID"})
			return
		}
		allowed, err := entities.Check(r.Context(), request)
		answerAuthzCheck(w, allowed, err)
	})
}

// forwardsCredential reports a forwarded browser credential: one identity source per call, never a stated actor beside it.
func forwardsCredential(r *http.Request) bool {
	return r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != ""
}

func decodeAuthzCheck[T any](w http.ResponseWriter, r *http.Request, request *T) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil || json.Unmarshal(raw, request) != nil {
		writeJSON(w, http.StatusBadRequest, app.FileCoreError{Code: "INVALID"})
		return false
	}
	return true
}

func answerAuthzCheck(w http.ResponseWriter, allowed bool, err error) {
	switch {
	case (err == nil && !allowed) || errors.Is(err, domain.ErrForbidden):
		writeJSON(w, http.StatusForbidden, app.FileCoreError{Code: "FORBIDDEN"})
	case err == nil:
		writeJSON(w, http.StatusOK, app.FileAccessResult{Allowed: true})
	case errors.Is(err, domain.ErrInvalid):
		writeJSON(w, http.StatusBadRequest, app.FileCoreError{Code: "INVALID"})
	case errors.Is(err, app.ErrFileOccurrenceAmbiguous):
		writeJSON(w, http.StatusConflict, app.FileCoreError{Code: "AMBIGUOUS_OCCURRENCE"})
	default:
		writeJSON(w, http.StatusServiceUnavailable, app.FileCoreError{Code: "UNAVAILABLE"})
	}
}

// CollaborationFileRoutes is served only on Core's private listener. The collaboration service
// supplies the gateway-authenticated actor; admission rechecks their document write and file reads.
func CollaborationFileRoutes(r chi.Router, place func(context.Context, app.CollaborationFilePlacement) (map[uuid.UUID]uuid.UUID, error)) {
	r.Post("/internal/collaboration/file-references", func(w http.ResponseWriter, r *http.Request) {
		var request app.CollaborationFilePlacement
		if !decodeAuthzCheck(w, r, &request) {
			return
		}
		if forwardsCredential(r) {
			writeJSON(w, http.StatusBadRequest, app.FileCoreError{Code: "INVALID"})
			return
		}
		files, err := place(r.Context(), request)
		switch {
		case err == nil:
			writeJSON(w, http.StatusOK, files)
		case errors.Is(err, domain.ErrInvalid):
			writeJSON(w, http.StatusBadRequest, app.FileCoreError{Code: "INVALID", Message: err.Error()})
		default:
			answerAuthzCheck(w, false, err)
		}
	})
}
