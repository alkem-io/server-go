package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/alkem-io/server-go/internal/fileref"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

type legacyImageDims struct {
	ImageWidth  *int `json:"imageWidth,omitempty"`
	ImageHeight *int `json:"imageHeight,omitempty"`
}

func legacyDimensions(metadata []byte) legacyImageDims {
	var dims legacyImageDims
	_ = json.Unmarshal(metadata, &dims)
	return dims
}

type legacyContentInfo struct {
	Hash string `json:"externalID"`
	MIME string `json:"mimeType"`
	Size int64  `json:"size"`
	legacyImageDims
}

func legacyContent(hash [32]byte, mime string, size int64, dims legacyImageDims) legacyContentInfo {
	return legacyContentInfo{Hash: hex.EncodeToString(hash[:]), MIME: mime, Size: size, legacyImageDims: dims}
}

func writeLegacyCreated(w http.ResponseWriter, file postgres.LegacyFile) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(struct {
		ID uuid.UUID `json:"id"`
		legacyContentInfo
	}{file.ID, legacyContent(file.Hash, file.MIME, file.Size, legacyDimensions(file.Metadata))})
}

func (h *legacyHandler) meta(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "invalid document ID")
		return
	}
	file, err := h.store.LegacyFileByID(r.Context(), id)
	if err != nil {
		h.fail(w, err, "")
		return
	}
	h.metrics.DocumentOp("meta")
	writeJSON(w, struct {
		ID        uuid.UUID  `json:"id"`
		Bucket    uuid.UUID  `json:"storageBucketId"`
		Creator   *uuid.UUID `json:"createdBy,omitempty"`
		Name      string     `json:"displayName"`
		Temporary bool       `json:"temporaryLocation"`
		Created   time.Time  `json:"createdDate"`
		legacyContentInfo
	}{file.ID, file.Bucket, file.Creator, file.Name, file.Temporary, file.CreatedAt,
		legacyContent(file.Hash, file.MIME, file.Size, legacyDimensions(file.Metadata))})
}

func (h *legacyHandler) fileContent(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "invalid document ID")
		return
	}
	file, reader, err := h.download.OpenInternalFile(r.Context(), id, nil)
	if errors.Is(err, domain.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "document not found")
		return
	}
	if err != nil {
		h.readError(w, err, "file not found on storage")
		return
	}
	h.metrics.DocumentOp("download")
	h.streamContent(w, r, reader, file, file.MIME)
}

func (h *legacyHandler) blobContent(w http.ResponseWriter, r *http.Request) {
	value := chi.URLParam(r, "hash")
	var hash [32]byte
	if len(value) != hex.EncodedLen(len(hash)) {
		writeJSONError(w, http.StatusBadRequest, "invalid content hash")
		return
	}
	if _, err := hex.Decode(hash[:], []byte(value)); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid content hash")
		return
	}
	// A renderer names the cached size level it needs and the image MIME it verified (#245); the bytes are then that copy.
	query, served := r.URL.Query(), "application/octet-stream"
	level := query.Get("size")
	if query.Has("size") {
		served = app.NormalizeMIME(query.Get("mime"))
		if _, known := app.ImageSizeLevel(level); !known || !strings.HasPrefix(served, "image/") {
			writeJSONError(w, http.StatusBadRequest, "invalid size level or image MIME")
			return
		}
	}
	file, err := h.store.LegacyBlobByHash(r.Context(), hash)
	if err != nil {
		h.readError(w, err, "blob not found")
		return
	}
	file.MIME = served
	file, reader, err := h.download.OpenInternalBlob(r.Context(), file, level)
	if err != nil {
		h.readError(w, err, "blob not found")
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if file.SizeLevel == "" {
		h.streamContent(w, r, reader, file, served)
		return
	}
	defer func() { _ = reader.Close() }()
	w.Header().Set("Content-Type", file.MIME)
	http.ServeContent(w, r, "", time.Time{}, reader)
}

func (h *legacyHandler) streamContent(w http.ResponseWriter, r *http.Request, reader app.BlobReader, file app.FileDownload, mime string) {
	defer func() { _ = reader.Close() }()
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Content-Length", strconv.FormatInt(file.Size, 10))
	w.WriteHeader(http.StatusOK)
	n, err := io.Copy(w, app.NewVerifiedFileReader(reader, file.Hash, file.Size)) // a warm cache hit is not checked by its open
	if (err != nil || n != file.Size) && r.Context().Err() == nil {
		h.logger.Error("internal file content broken", zap.Int64("size", file.Size), zap.Int64("sent", n), zap.Error(err))
		panic(http.ErrAbortHandler)
	}
}

func (h *legacyHandler) readError(w http.ResponseWriter, err error, missing string) {
	if errors.Is(err, domain.ErrNotFound) || errors.Is(err, app.ErrBlobMissing) {
		writeJSONError(w, http.StatusNotFound, missing)
		return
	}
	h.logger.Error("failed to read file from storage", zap.Error(err))
	writeJSONError(w, http.StatusInternalServerError, "internal error")
}

func (h *legacyHandler) replaceContent(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "invalid document ID")
		return
	}
	body := newProgressReader(w, r.Body, math.MaxInt64, h.stall) // no body cap
	defer func() { _ = body.Close() }()
	ctx := h.asSystem(r)
	var input io.Reader = body
	owner, err := h.store.CollaborativeFileOwner(ctx, id)
	if err != nil {
		h.ingestError(w, err)
		return
	}
	if owner != uuid.Nil {
		raw, err := io.ReadAll(body)
		if err == nil {
			var owned []uuid.UUID
			owned, err = h.store.CollaborationFileIDs(ctx, owner)
			if err == nil {
				err = fileref.ValidateSnapshot(raw, "", h.fileOrigin, owned)
			}
		}
		var invalid *fileref.UnavailableReference
		if errors.As(err, &invalid) {
			writeLegacyRejection(w, "UNAVAILABLE_FILE_REFERENCE", invalid, nil)
			return
		}
		if err != nil {
			h.ingestError(w, err)
			return
		}
		input = bytes.NewReader(raw)
	}
	file, err := h.ingest.ReplaceTrustedContent(ctx, id, input)
	var mismatch *app.FileMIMEMismatch
	switch {
	case err == nil:
		writeJSON(w, legacyContent(file.Hash, file.MIME, file.Size, legacyImageDims{file.ImageWidth, file.ImageHeight}))
	case errors.Is(err, domain.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "document not found")
	case errors.Is(err, app.ErrContentEmpty):
		writeLegacyRejection(w, "EMPTY_CONTENT", err, nil)
	case errors.As(err, &mismatch):
		writeLegacyRejection(w, "MIME_MISMATCH", err, &legacyMimeMismatch{Known: mismatch.Known, Detected: mismatch.Detected})
	case errors.Is(err, domain.ErrConflict):
		writeJSONError(w, http.StatusConflict, "document content changed concurrently or conflicts with another document in this bucket")
	default:
		h.ingestError(w, err)
	}
}

type legacyMimeMismatch struct {
	Known    string `json:"knownMime"`
	Detected string `json:"detectedMime"`
}

func writeLegacyRejection(w http.ResponseWriter, code string, err error, detail *legacyMimeMismatch) {
	id := logging.ErrorID(w, code)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = json.NewEncoder(w).Encode(struct {
		Code    string              `json:"code"`
		Error   string              `json:"error"`
		ErrorID uuid.UUID           `json:"errorId"`
		Detail  *legacyMimeMismatch `json:"detail,omitempty"`
	}{code, err.Error(), id, detail})
}
