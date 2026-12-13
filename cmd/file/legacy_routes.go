package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

// legacyHandler serves the internal routes kept, marked potentially removable:
// file-service's PATCH, DELETE and content-batch on the internal
// listener, as the one system actor, over the canonical services. Requests, limits and error bodies
// are file-service's (internal/adapter/inbound/http document_handler.go, content_batch_handler.go, response.go at e1f7f37).
type legacyHandler struct {
	fileOrigin    string
	store         *postgres.Store
	ingest        *app.FileIngestService
	stall         time.Duration
	maxUploadSize int64
	deletes       *app.FileDeleteService
	download      *app.FileDownloadService
	system        uuid.UUID
	logger        *zap.Logger
	metrics       *app.FileMetrics
}

func legacyRoutes(r chi.Router, h *legacyHandler) {
	r.Post("/internal/file", h.create)
	r.Post("/internal/file/copy", h.copy)
	r.Get("/internal/file/{id}/meta", h.meta)
	r.Get("/internal/file/{id}/content", h.fileContent)
	r.Get("/internal/blob/{hash}/content", h.blobContent)
	r.Get("/internal/blob/{hash}/search-text", h.documentSearchText)
	r.Put("/internal/file/{id}/content", h.replaceContent)
	r.Patch("/internal/file/{id}", h.update)
	r.Delete("/internal/file/{id}", h.delete)
	r.Post("/internal/file/content-batch", h.contentBatch)
}

const (
	// file-service's bounds: 256 ids, a request body under 16 KiB, at most 32 MiB of content in one response
	maxContentBatchSize                = 256
	maxContentBatchRequestBytes  int64 = 16 << 10
	maxContentBatchResponseBytes int64 = 32 << 20
	maxLegacyJSONRequestBytes    int64 = 1 << 20
)

type updateFileRequest struct {
	Expected    *uuid.UUID `json:"expectedStorageBucketId"`
	Bucket      *uuid.UUID `json:"storageBucketId"`
	Creator     *uuid.UUID `json:"createdBy"`
	DisplayName *string    `json:"displayName"`
	Temporary   *bool      `json:"temporaryLocation"`
}

type updateFileResponse struct {
	ID                uuid.UUID `json:"id"`
	StorageBucketID   uuid.UUID `json:"storageBucketId"`
	TemporaryLocation bool      `json:"temporaryLocation"`
	DisplayName       string    `json:"displayName"`
	legacyImageDims
}

func (h *legacyHandler) update(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "invalid document ID")
		return
	}
	var body updateFileRequest
	raw, ok := decodeStrictJSON(w, r, &body, maxLegacyJSONRequestBytes)
	if !ok {
		return
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	_, setCreator := fields["createdBy"]
	if err := validateLegacyUpdate(body, fields, setCreator); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	var state *string
	if body.Temporary != nil {
		next := "attached"
		if *body.Temporary {
			next = "never"
		}
		state = &next
	}
	file, err := h.store.PatchLegacyFile(h.asSystem(r), postgres.LegacyFilePatch{File: id, Expected: body.Expected,
		Bucket: body.Bucket, Creator: body.Creator, SetCreator: setCreator, Name: body.DisplayName, State: state})
	if err != nil {
		h.fail(w, err, "document is no longer in the expected storage bucket")
		return
	}
	h.metrics.DocumentOp("update")
	writeJSON(w, updateFileResponse{ID: file.ID, StorageBucketID: file.Bucket, TemporaryLocation: file.Temporary,
		DisplayName: file.Name, legacyImageDims: legacyDimensions(file.Metadata)})
}

func validateLegacyUpdate(body updateFileRequest, fields map[string]json.RawMessage, setCreator bool) error {
	if body.Bucket == nil && body.Temporary == nil && body.DisplayName == nil && !setCreator {
		return errors.New("no fields to update")
	}
	if _, exists := fields["expectedStorageBucketId"]; exists && body.Expected == nil {
		return errors.New("expectedStorageBucketId must not be null")
	}
	for _, supplied := range []struct {
		name string
		id   *uuid.UUID
	}{{"storageBucketId", body.Bucket}, {"createdBy", body.Creator}, {"expectedStorageBucketId", body.Expected}} {
		if supplied.id != nil && *supplied.id == uuid.Nil {
			return fmt.Errorf("invalid %s", supplied.name)
		}
	}
	if body.DisplayName != nil {
		return validLegacyDisplayName(*body.DisplayName)
	}
	return nil
}

// delete is DELETE /internal/file/{id}: the canonical deletion with no caller-privilege verdict, the internal caller having
// authorized already; the business refusals (a chat attachment, a document's content or attestation's payload) still apply.
func (h *legacyHandler) delete(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "invalid document ID")
		return
	}
	var expected *uuid.UUID
	if values, present := r.URL.Query()["expectedStorageBucketId"]; present {
		bucket, parseErr := uuid.Parse(values[0])
		if len(values) != 1 || parseErr != nil || bucket == uuid.Nil {
			writeJSONError(w, http.StatusBadRequest, "expectedStorageBucketId must be a UUID")
			return
		}
		expected = &bucket
	}
	if _, err := h.deletes.DeleteForTrustedCaller(r.Context(), id, expected); err != nil {
		h.fail(w, err, "source bucket changed or document missing")
		return
	}
	h.metrics.DocumentOp("delete")
	writeJSON(w, struct{}{})
}

type contentBatchRequest struct {
	IDs []uuid.UUID `json:"ids"`
}

type contentBatchItem struct {
	ID            uuid.UUID `json:"id"`
	Found         bool      `json:"found"`
	MimeType      string    `json:"mimeType,omitempty"`
	ContentBase64 string    `json:"contentBase64,omitempty"`
	Error         string    `json:"error,omitempty"`
}

// contentBatch is POST /internal/file/content-batch: each id's verified bytes in request order, duplicates and per-item misses
// included; the ids are typed UUIDs, so a malformed one refuses the request at the edge (typed-UUID rule).
func (h *legacyHandler) contentBatch(w http.ResponseWriter, r *http.Request) {
	var body contentBatchRequest
	if _, ok := decodeStrictJSON(w, r, &body, maxContentBatchRequestBytes); !ok {
		return
	}
	switch {
	case len(body.IDs) == 0:
		writeJSONError(w, http.StatusBadRequest, "ids must not be empty")
		return
	case len(body.IDs) > maxContentBatchSize:
		writeJSONError(w, http.StatusBadRequest, "too many ids in one batch")
		return
	case slices.Contains(body.IDs, uuid.Nil):
		writeJSONError(w, http.StatusBadRequest, "ids must be UUIDs")
		return
	}
	results := h.download.ReadContentBatch(r.Context(), body.IDs, maxContentBatchResponseBytes)
	items := make([]contentBatchItem, 0, len(body.IDs))
	for i, id := range body.IDs {
		items = append(items, h.batchItem(id, results[i]))
	}
	writeJSON(w, struct {
		Items []contentBatchItem `json:"items"`
	}{items})
}

func (h *legacyHandler) batchItem(id uuid.UUID, result app.BatchContent) contentBatchItem {
	if result.Found {
		return contentBatchItem{ID: id, Found: true, MimeType: result.MIME, ContentBase64: base64.StdEncoding.EncodeToString(result.Content)}
	}
	reason := "backend unavailable"
	switch {
	case errors.Is(result.Err, domain.ErrNotFound):
		reason = "document not found"
	case errors.Is(result.Err, app.ErrBlobMissing), errors.Is(result.Err, os.ErrNotExist):
		reason = "content not found"
	case errors.Is(result.Err, app.ErrBatchContentLimit):
		reason = "batch content limit exceeded"
	default:
		h.logger.Warn("content-batch: content read failed for id", zap.Stringer("id", id), zap.Error(result.Err))
	}
	return contentBatchItem{ID: id, Error: reason}
}

func (h *legacyHandler) asSystem(r *http.Request) context.Context {
	return app.WithActor(r.Context(), app.ActorContext{Requester: h.system, Effective: h.system})
}

func (h *legacyHandler) fail(w http.ResponseWriter, err error, conflict string) {
	switch {
	case errors.Is(err, domain.ErrInvalid):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "document not found")
	case errors.Is(err, domain.ErrConflict):
		writeJSONError(w, http.StatusConflict, conflict)
	case errors.Is(err, domain.ErrForbidden):
		writeJSONError(w, http.StatusForbidden, "the file's references are owner-managed")
	default:
		h.logger.Error("internal file route failed", zap.Error(err))
		writeJSONError(w, http.StatusInternalServerError, "internal error")
	}
}

// decodeStrictJSON is file-service's decodeStrictJSON: a bounded body, unknown fields and trailing data refused (413/400).
func decodeStrictJSON[T any](w http.ResponseWriter, r *http.Request, dst *T, limit int64) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return nil, false
		}
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return nil, false
	}
	if err := decodeBytes(raw, dst); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return nil, false
	}
	return raw, true
}

func decodeBytes[T any](raw []byte, dst *T) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("trailing data after first object")
	}
	return nil
}

// writeJSONError is file-service's error body: the status text and a message.
func writeJSONError(w http.ResponseWriter, status int, message string) {
	id := logging.ErrorID(w, "HTTP_"+strconv.Itoa(status))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error   string    `json:"error"`
		Message string    `json:"message"`
		ErrorID uuid.UUID `json:"errorId"`
	}{http.StatusText(status), message, id})
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(body)
}
