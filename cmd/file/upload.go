package main

import (
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

type uploadResponse struct {
	ID     uuid.UUID `json:"id"`
	MIME   string    `json:"mime"`
	Size   int64     `json:"size"`
	Reused bool      `json:"reused"`
}

type uploadHandler struct {
	ingest   *app.FileIngestService
	verifier app.UploadTokenVerifier
	stall    time.Duration
	logger   *zap.Logger
	preview  func(uuid.UUID, uuid.UUID) bool
}

func uploadRoutes(r chi.Router, h *uploadHandler) {
	r.Put("/api/storage/{bucket}/files", h.put)
}

// put is the browser upload: the core-signed token is verified locally and expires at request
// start; the declared type and length are gated before staging; the body is the file's bytes, its name the Content-Disposition
// filename. Create answers 201. Replacement and a retry of a published file answer 200.
func (h *uploadHandler) put(w http.ResponseWriter, r *http.Request) {
	bucket, err := uuid.Parse(chi.URLParam(r, "bucket"))
	if err != nil {
		h.fail(w, domain.ErrNotFound)
		return
	}
	token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !bearer {
		h.fail(w, app.ErrInvalidUploadToken)
		return
	}
	claims, err := h.verifier.VerifyUpload(r.Context(), token, time.Now())
	if err != nil {
		h.fail(w, app.ErrInvalidUploadToken)
		return
	}
	// A purpose-bound token belongs to its own flow, never to the browser upload.
	if claims.Bucket != bucket || claims.Purpose != "" {
		h.fail(w, domain.ErrForbidden)
		return
	}
	name, err := uploadName(r.Header.Get("Content-Disposition"))
	if err != nil {
		h.fail(w, domain.ErrInvalid)
		return
	}
	if r.ContentLength > claims.MaxSize {
		h.ingest.Metrics.ObserveIngest(app.ErrFileSize)
		h.fail(w, app.ErrFileSize)
		return
	}
	body := newProgressReader(w, r.Body, claims.MaxSize, h.stall)
	defer func() { _ = body.Close() }()
	file, err := h.ingest.Ingest(r.Context(), app.FileUpload{UploadClaims: claims, Name: name}, r.Header.Get("Content-Type"), body)
	if err != nil {
		h.fail(w, err)
		return
	}
	status := http.StatusCreated
	if claims.Action == app.UploadReplaceContent && !file.Reused && h.preview != nil {
		h.preview(claims.Owner, file.ID)
	}
	if file.Reused || claims.Action == app.UploadReplaceContent {
		status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(uploadResponse{ID: file.ID, MIME: file.MIME, Size: file.Size, Reused: file.Reused})
}

func (h *uploadHandler) fail(w http.ResponseWriter, err error) {
	if errors.Is(err, app.ErrInvalidUploadToken) {
		id := logging.ErrorID(w, "HTTP_401")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(struct {
			Error   string    `json:"error"`
			ErrorID uuid.UUID `json:"errorId"`
		}{"invalid_upload_token", id})
		return
	}
	if httpadapter.WriteFileError(w, err) == http.StatusInternalServerError {
		h.logger.Error("file upload failed", zap.Error(err))
	}
}

// dispositionParam is one Content-Disposition parameter: its name, and its value, quoted (holding ; or =) or not.
var dispositionParam = regexp.MustCompile(`;\s*([^\s=;]+)\s*=\s*("(?:[^"\\]|\\.)*"|[^;]*)`)

// uploadName is the Content-Disposition filename; a name no text column can hold is refused before any byte is staged
// (file-service validateStorableText). The filename* value is decoded here, not by mime: clients build it with
// encodeURIComponent, which leaves ( and ) raw, and mime refuses those and drops an undecodable value silently.
func uploadName(disposition string) (string, error) {
	if disposition == "" {
		return "", nil
	}
	head, value, found := disposition, "", false
	for _, m := range dispositionParam.FindAllStringSubmatchIndex(disposition, -1) {
		if strings.EqualFold(disposition[m[2]:m[3]], "filename*") {
			head, value, found = disposition[:m[0]]+disposition[m[1]:], disposition[m[4]:m[5]], true
			break
		}
	}
	_, params, err := mime.ParseMediaType(head)
	if err != nil {
		return "", err
	}
	name := params["filename"]
	if found {
		parts := strings.SplitN(strings.TrimSpace(value), "'", 3)
		if len(parts) != 3 || !strings.EqualFold(parts[0], "UTF-8") {
			return "", errors.New("filename* must be UTF-8''<percent-encoded name>")
		}
		if name, err = url.PathUnescape(parts[2]); err != nil {
			return "", err
		}
	}
	if !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return "", errors.New("filename must be valid UTF-8 without NUL")
	}
	return name, nil
}
