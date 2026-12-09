package http

import (
	"errors"
	"net/http"
	"regexp"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type fileDownloadHandler struct {
	service *app.FileDownloadService
	logger  *zap.Logger
}

func FileDownloadRoutes(router chi.Router, service *app.FileDownloadService, logger *zap.Logger) {
	h := &fileDownloadHandler{service: service, logger: logger}
	if service.Metrics != nil {
		router = router.With(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				response := &statusWriter{ResponseWriter: w, status: http.StatusOK}
				next.ServeHTTP(response, r)
				service.Metrics.ObserveDownload(response.status)
			})
		})
	}
	router.Get("/api/files/{file}", h.get)
	// The kept legacy chat-attachment route (legacy file-service public_handler.go ServeByReference,
	// GET and the attachment-readiness HEAD).
	router.Get(byReferencePath, h.byReference)
	router.Head(byReferencePath, h.byReference)
}

const byReferencePath = "/api/private/rest/storage/file/by-reference"

// legacyMediaID is the legacy client's media id shape (client-web userMessaging/models.ts mapMessageAttachment).
var legacyMediaID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// byReference serves a chat attachment by its legacy bucket and media id: the media id names the room's mxc locator, and the
// bytes are read through that message occurrence, READ on the file through the room. The import keeps
// no legacy bucket id, so bucketId is checked for its legacy shape, one valid id, and serves no other purpose.
func (h *fileDownloadHandler) byReference(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	bucket, err := uuid.Parse(query.Get("bucketId"))
	if len(query["bucketId"]) != 1 || err != nil || bucket == uuid.Nil || len(query["ref"]) != 1 || !legacyMediaID.MatchString(query.Get("ref")) {
		writeError(w, http.StatusBadRequest, "invalid_file_reference")
		return
	}
	reference, err := h.service.ResolveMediaReference(r.Context(), query.Get("ref"))
	if err != nil {
		h.openFailure(w, uuid.Nil, err)
		return
	}
	slot := "media"
	h.serve(w, r, reference.File, app.FileAccessRequest{Owner: &reference.Room, Slot: &slot}, "")
}

// get streams authorized file bytes with Range and hash-ETag support.
// Optional owner and slot select an exact public occurrence name; both are required together.
// Invalid or ambiguous occurrences return 400; a denied or absent file 403; an authorized file whose bytes no target holds
// 404; core unavailable 503; a storage or database failure 500.
func (h *fileDownloadHandler) get(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "file"))
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	occurrence := app.FileAccessRequest{}
	query := r.URL.Query()
	if query.Has("owner") {
		owner, parseErr := uuid.Parse(query.Get("owner"))
		if parseErr != nil {
			writeError(w, 400, "invalid_file_occurrence")
			return
		}
		occurrence.Owner = &owner
	}
	if query.Has("slot") {
		slot := query.Get("slot")
		occurrence.Slot = &slot
	}
	level := query.Get("size")
	if _, known := app.ImageSizeLevel(level); query.Has("size") && (len(query["size"]) != 1 || !known) {
		writeError(w, http.StatusBadRequest, "invalid_file_size_level")
		return
	}
	h.serve(w, r, id, occurrence, level)
}

// serve is one download through core's verdict for the file and, when given, the occurrence that names it.
func (h *fileDownloadHandler) serve(w http.ResponseWriter, r *http.Request, id uuid.UUID, occurrence app.FileAccessRequest, level string) {
	values := r.Header.Values(middleware.ForwardedActorIDHeader)
	if len(values) != 1 {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	actor, err := uuid.Parse(values[0])
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	if actor == uuid.Nil {
		actor = entity.AnonymousActorID
	}
	grant, err := h.service.Verdicts.FileAccess(r.Context(), fileverdict.FileRequest{
		FileID: id, Actor: actor, Owner: occurrence.Owner, Slot: occurrence.Slot,
	})
	if err != nil {
		verdictFailure(w, err)
		return
	}
	var revalidation *[32]byte
	if level == "" {
		revalidation = revalidationHash(r.Header.Get("If-None-Match"))
	}
	file, reader, err := h.service.Open(r.Context(), grant, false, level, revalidation)
	if err != nil {
		h.openFailure(w, id, err)
		return
	}
	if reader == nil {
		notModified(w, file)
		return
	}
	serveDownloadedFile(w, r, file, reader)
}

// verdictFailure maps core's answer: its named refusals keep their codes, a denial is the one masked 403, and anything
// that is not a verdict (core 5xx, transport, timeout) is 503, never a denial.
func verdictFailure(w http.ResponseWriter, err error) {
	var core *app.FileCoreFailure
	switch {
	case errors.Is(err, fileverdict.ErrInvalidOccurrence), errors.As(err, &core) && core.Status == http.StatusBadRequest:
		writeError(w, http.StatusBadRequest, "invalid_file_occurrence")
	case errors.As(err, &core) && core.Status == http.StatusConflict:
		writeError(w, http.StatusBadRequest, "ambiguous_file_occurrence")
	case errors.Is(err, fileverdict.ErrDenied), errors.Is(err, domain.ErrForbidden),
		errors.As(err, &core) && core.Status == http.StatusForbidden:
		writeError(w, http.StatusForbidden, "file_access_denied")
	default:
		writeError(w, http.StatusServiceUnavailable, "core_unavailable")
	}
}

func (h *fileDownloadHandler) openFailure(w http.ResponseWriter, file uuid.UUID, err error) {
	switch {
	case errors.Is(err, app.ErrFileOccurrenceAmbiguous):
		writeError(w, http.StatusBadRequest, "ambiguous_file_occurrence")
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, app.ErrBlobMissing):
		writeError(w, http.StatusNotFound, "not_found")
	default:
		h.logger.Error("file download failed", zap.String("fileID", file.String()), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "file_unavailable")
	}
}
