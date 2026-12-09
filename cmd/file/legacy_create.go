package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// create ports file-service's streaming multipart create. The file may precede metadata. The verbatim flag applies when
// staging begins, so a later contradictory value is rejected, matching document_handler.go.
func (h *legacyHandler) create(w http.ResponseWriter, r *http.Request) {
	body := newProgressReader(w, r.Body, h.maxUploadSize, h.stall)
	defer func() { _ = body.Close() }()
	r.Body = body
	parts, err := r.MultipartReader()
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid multipart form")
		return
	}
	stage, fields, err := h.readLegacyUpload(r.Context(), parts)
	if err != nil {
		h.createIngestError(w, err)
		return
	}
	defer func() { _ = stage.Discard() }()
	input, maxSize, mimes, err := legacyCreateInput(fields)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := h.asSystem(r)
	if maxSize > 0 && stage.Blob.Size > maxSize {
		h.createIngestError(w, app.ErrFileSize)
		return
	}
	if len(mimes) > 0 && !slices.Contains(mimes, stage.Detected) {
		h.createIngestError(w, app.ErrFileMIME)
		return
	}
	file, err := h.store.CreateLegacyFile(ctx, input, stage)
	if err != nil {
		h.createIngestError(w, err)
		return
	}
	h.metrics.ObserveIngest(nil)
	h.metrics.DocumentOp("create")
	writeLegacyCreated(w, file)
}

func (h *legacyHandler) readLegacyUpload(ctx context.Context, parts *multipart.Reader) (stage app.TrustedFileStage, fields map[string]string, err error) {
	fields = map[string]string{}
	var stagedSkip bool
	defer func() {
		if err != nil && stage.Discard != nil {
			_ = stage.Discard()
		}
	}()
	for {
		part, err := parts.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stage, nil, fmt.Errorf("invalid multipart body: %w", err)
		}
		key := part.FormName()
		if key == "file" {
			if stage.Discard != nil {
				return stage, nil, fmt.Errorf("duplicate file part: %w", domain.ErrInvalid)
			}
			stagedSkip, _ = legacyFormBool(fields["skipImageProcessing"], "skipImageProcessing", false)
			stage, err = h.ingest.StageTrustedFile(ctx, part, part.Header.Get("Content-Type"), stagedSkip)
			if err != nil {
				return stage, nil, err
			}
		} else if err := legacyCreateField(fields, key, part, stage.Discard != nil, stagedSkip); err != nil {
			return stage, nil, err
		}
		_ = part.Close()
	}
	if stage.Discard == nil {
		return stage, nil, fmt.Errorf("missing file part: %w", domain.ErrInvalid)
	}
	return stage, fields, nil
}

func legacyCreateField(fields map[string]string, key string, part io.Reader, staged, stagedSkip bool) error {
	const maxField = 16 << 10
	raw, err := io.ReadAll(io.LimitReader(part, maxField+1))
	if err != nil {
		return err
	}
	if len(raw) > maxField {
		return fmt.Errorf("%s exceeds the 16 KiB field limit: %w", sanitizeLegacyField(key), domain.ErrInvalid)
	}
	value := string(raw)
	switch key {
	case "displayName", "storageBucketId", "createdBy", "temporaryLocation", "allowedMimeTypes", "maxFileSize":
	case "skipImageProcessing":
		skip, err := legacyFormBool(value, key, false)
		if err != nil {
			return err
		}
		if staged && skip != stagedSkip {
			if skip {
				return fmt.Errorf("skipImageProcessing must be sent before the file part: %w", domain.ErrInvalid)
			}
			return fmt.Errorf("skipImageProcessing contradicts the value the file part was staged under: %w", domain.ErrInvalid)
		}
	default:
		return fmt.Errorf("unknown multipart field: %s: %w", sanitizeLegacyField(key), domain.ErrInvalid)
	}
	fields[key] = value
	return nil
}

func sanitizeLegacyField(name string) string {
	name = name[:min(len(name), 64)]
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r >= 0x7f {
			return '_'
		}
		return r
	}, name)
}

func legacyCreateInput(fields map[string]string) (postgres.LegacyCreateFile, int64, []string, error) {
	name := fields["displayName"]
	if err := validLegacyDisplayName(name); err != nil {
		return postgres.LegacyCreateFile{}, 0, nil, err
	}
	bucket, err := requiredLegacyUUID(fields["storageBucketId"], "storageBucketId")
	if err != nil {
		return postgres.LegacyCreateFile{}, 0, nil, err
	}
	creator, err := optionalLegacyUUID(fields["createdBy"], "createdBy")
	if err != nil {
		return postgres.LegacyCreateFile{}, 0, nil, err
	}
	temporary, err := legacyFormBool(fields["temporaryLocation"], "temporaryLocation", false)
	if err != nil {
		return postgres.LegacyCreateFile{}, 0, nil, err
	}
	var maxSize int64
	if fields["maxFileSize"] != "" {
		maxSize, err = strconv.ParseInt(fields["maxFileSize"], 10, 64)
		if err != nil || maxSize < 0 {
			return postgres.LegacyCreateFile{}, 0, nil, errors.New("invalid maxFileSize: must be a non-negative integer")
		}
	}
	var mimes []string
	for value := range strings.SplitSeq(fields["allowedMimeTypes"], ",") {
		if normalized := app.NormalizeMIME(strings.TrimSpace(value)); normalized != "" {
			mimes = append(mimes, normalized)
		}
	}
	return postgres.LegacyCreateFile{Bucket: bucket, Creator: creator, Name: name, Temporary: temporary}, maxSize, mimes, nil
}

type legacyCopyRequest struct {
	Source      uuid.UUID  `json:"sourceId"`
	Destination uuid.UUID  `json:"destinationBucketId"`
	Creator     *uuid.UUID `json:"createdBy"`
	DisplayName *string    `json:"displayName"`
}

func (h *legacyHandler) copy(w http.ResponseWriter, r *http.Request) {
	var req legacyCopyRequest
	if _, ok := decodeStrictJSON(w, r, &req, maxLegacyJSONRequestBytes); !ok {
		return
	}
	for _, field := range []struct {
		name  string
		value *uuid.UUID
	}{{"sourceId", &req.Source}, {"destinationBucketId", &req.Destination}, {"createdBy", req.Creator}} {
		if field.value != nil && *field.value == uuid.Nil {
			writeJSONError(w, http.StatusBadRequest, field.name+" cannot be the nil UUID")
			return
		}
	}
	if req.DisplayName != nil {
		if err := validLegacyDisplayName(*req.DisplayName); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	file, err := h.store.CopyLegacyFile(r.Context(), postgres.LegacyCopyFile{Source: req.Source, Bucket: req.Destination, Creator: req.Creator,
		Name: req.DisplayName})
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "source document not found")
			return
		}
		h.ingestError(w, err)
		return
	}
	h.metrics.DocumentOp("copy")
	writeLegacyCreated(w, file)
}

func requiredLegacyUUID(value, field string) (uuid.UUID, error) {
	id, err := uuid.Parse(value)
	if err != nil {
		return uuid.Nil, fmt.Errorf("invalid %s", field)
	}
	if id == uuid.Nil {
		return uuid.Nil, fmt.Errorf("%s cannot be the nil UUID", field)
	}
	return id, nil
}

func optionalLegacyUUID(value, field string) (*uuid.UUID, error) {
	if value == "" {
		return nil, nil
	}
	id, err := requiredLegacyUUID(value, field)
	return &id, err
}

func legacyFormBool(value, field string, fallback bool) (bool, error) {
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("invalid %s: must be true or false: %w", field, domain.ErrInvalid)
	}
	return parsed, nil
}

func validLegacyDisplayName(name string) error {
	switch {
	case !utf8.ValidString(name):
		return errors.New("displayName must be valid UTF-8")
	case strings.ContainsRune(name, 0):
		return errors.New("displayName must not contain NUL bytes")
	case strings.TrimSpace(name) == "":
		return errors.New("displayName must not be empty or whitespace-only")
	case len(name) > 512:
		return errors.New("displayName exceeds maximum length of 512 bytes")
	case strings.ContainsAny(name, `/\`):
		return errors.New("displayName must not contain path separators ('/' or '\\')")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return errors.New("displayName must not contain control characters")
		}
	}
	return nil
}

func (h *legacyHandler) createIngestError(w http.ResponseWriter, err error) {
	h.metrics.ObserveIngest(err)
	h.ingestError(w, err)
}

func (h *legacyHandler) ingestError(w http.ResponseWriter, err error) {
	var limit *http.MaxBytesError
	switch {
	case errors.As(err, &limit):
		writeJSONError(w, http.StatusRequestEntityTooLarge, "upload exceeds the configured size limit")
	case errors.Is(err, app.ErrFileSize):
		writeJSONError(w, http.StatusRequestEntityTooLarge, "file too large")
	case errors.Is(err, app.ErrUploadStalled):
		writeJSONError(w, http.StatusRequestTimeout, "upload stalled: no bytes received within the idle timeout")
	case errors.Is(err, app.ErrFileMIME):
		writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported media type")
	case errors.Is(err, app.ErrFileQuota):
		httpadapter.WriteFileError(w, err)
	case errors.Is(err, app.ErrImagePixelBudget):
		writeLegacyRejection(w, "PIXEL_BUDGET_EXCEEDED", err, nil)
	case errors.Is(err, app.ErrImageProcessing):
		writeJSONError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, domain.ErrConflict):
		writeJSONError(w, http.StatusConflict, "document conflicts with an existing row")
	case errors.Is(err, domain.ErrInvalid):
		writeJSONError(w, http.StatusBadRequest, strings.TrimSuffix(err.Error(), ": "+domain.ErrInvalid.Error()))
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.ErrClosedPipe), strings.Contains(err.Error(), "multipart"):
		writeJSONError(w, http.StatusBadRequest, "upload aborted before completion")
	default:
		h.logger.Error("failed to store internal file", zap.Error(err))
		writeJSONError(w, http.StatusInternalServerError, "internal error")
	}
}
