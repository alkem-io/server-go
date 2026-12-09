package http

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/domain"
)

type MatrixMediaDeps struct {
	Download       *app.FileDownloadService
	Core           app.MatrixFileCore
	Ingest         *app.FileIngestService
	UploadVerifier app.UploadTokenVerifier
	UploadBody     func(http.ResponseWriter, io.ReadCloser, int64) io.ReadCloser
	Thumbnails     app.ImageThumbnailer
	Boundary       func(http.Handler) http.Handler
	Logger         *zap.Logger
}

func MatrixMediaRoutes(r chi.Router, d MatrixMediaDeps) error {
	if d.Download == nil || d.Download.Verdicts == nil || d.Core == nil || d.Ingest == nil || d.UploadVerifier == nil ||
		d.UploadBody == nil || d.Boundary == nil || d.Logger == nil {
		return fmt.Errorf("matrix media dependencies missing: %w", domain.ErrKindUnbound)
	}
	r.Group(func(r chi.Router) {
		r.Use(d.Boundary)
		const base = "/_matrix/client/v1/media"
		get := func(thumbnail bool) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { d.download(w, r, thumbnail) }
		}
		r.Get(base+"/download/{server}/{id}", get(false))
		r.Get(base+"/download/{server}/{id}/{name}", get(false))
		r.Get(base+"/thumbnail/{server}/{id}", get(true))
		r.Get(base+"/config", d.config)
		r.Post("/_matrix/media/v3/upload", d.upload)
	})
	return nil
}

func (d MatrixMediaDeps) upload(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	name := query.Get("filename")
	if err != nil || !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		d.fail(w, domain.ErrInvalid)
		return
	}
	mime := app.NormalizeMIME(r.Header.Get("Content-Type"))
	if mime == "" {
		mime = "application/octet-stream"
	}
	ctx := r.Context()
	credentials := fileverdict.MatrixRequest{ActorContext: r.Header.Get(middleware.ForwardedActorHeader)}
	// Chunked uploads have no declared size. The reader and ingest enforce the actual byte cap.
	admission, err := d.Core.MatrixMediaUploadAdmit(ctx, credentials, mime, max(0, r.ContentLength))
	if err != nil {
		d.fail(w, err)
		return
	}
	claims, err := d.UploadVerifier.VerifyUpload(ctx, admission.Intent, time.Now())
	if err != nil || claims.Action != app.UploadStageMedia || claims.Purpose != app.MatrixUploadPurpose {
		d.fail(w, app.ErrInvalidUploadToken)
		return
	}
	if r.ContentLength > claims.MaxSize {
		d.fail(w, app.ErrFileSize)
		return
	}
	body := d.UploadBody(w, r.Body, claims.MaxSize)
	defer func() { _ = body.Close() }()
	file, err := d.Ingest.Ingest(ctx, app.FileUpload{UploadClaims: claims, Name: name}, mime, body)
	if err != nil {
		if errors.Is(err, domain.ErrForbidden) {
			writeJSON(w, http.StatusForbidden, map[string]string{"errcode": "M_FORBIDDEN", "error": http.StatusText(http.StatusForbidden)})
		} else {
			d.fail(w, err)
		}
		return
	}
	complete, err := d.Core.MatrixMediaUploadComplete(ctx, credentials, admission.Intent, file.ID)
	if err != nil {
		d.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, complete)
}

func (d MatrixMediaDeps) download(w http.ResponseWriter, r *http.Request, thumbnail bool) {
	credentials := fileverdict.MatrixRequest{ActorContext: r.Header.Get(middleware.ForwardedActorHeader)}
	var err error
	credentials.ServerName, err = url.PathUnescape(chi.URLParam(r, "server"))
	if err != nil {
		d.fail(w, fileverdict.ErrDenied)
		return
	}
	credentials.MediaID, err = url.PathUnescape(chi.URLParam(r, "id"))
	if err != nil {
		d.fail(w, fileverdict.ErrDenied)
		return
	}
	grant, err := d.Download.Verdicts.MatrixMediaRead(r.Context(), credentials)
	if err != nil {
		d.fail(w, err)
		return
	}
	file, reader, err := d.Download.Open(r.Context(), grant, thumbnail, "")
	if err != nil {
		d.fail(w, err)
		return
	}
	if thumbnail {
		d.thumbnail(w, r, reader)
		return
	}
	file.Name, file.Extension, file.DetectExtension = file.OriginalName, "", false
	if name := chi.URLParam(r, "name"); name != "" {
		decoded, decodeErr := url.PathUnescape(name)
		if decodeErr != nil {
			_ = reader.Close()
			d.fail(w, fileverdict.ErrDenied)
			return
		}
		file.Name = decoded
	}
	serveDownloadedFile(w, r, file, reader)
}

func (d MatrixMediaDeps) thumbnail(w http.ResponseWriter, r *http.Request, reader app.BlobReader) {
	defer func() { _ = reader.Close() }()
	q := r.URL.Query()
	width, widthErr := strconv.ParseInt(q.Get("width"), 10, 32)
	height, heightErr := strconv.ParseInt(q.Get("height"), 10, 32)
	method := q.Get("method")
	if widthErr != nil || heightErr != nil || width < 1 || height < 1 || (method != "" && method != "crop" && method != "scale") {
		d.fail(w, domain.ErrInvalid)
		return
	}
	if d.Thumbnails == nil {
		d.fail(w, app.ErrImagingUnavailable)
		return
	}
	var image bytes.Buffer
	if err := d.Thumbnails.Thumbnail(r.Context(), reader, &image, int(width), int(height), method == "crop"); err != nil {
		d.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(image.Bytes())
}

func (d MatrixMediaDeps) config(w http.ResponseWriter, r *http.Request) {
	result, err := d.Core.MatrixMediaConfig(r.Context(), fileverdict.MatrixRequest{ActorContext: r.Header.Get(middleware.ForwardedActorHeader)})
	if err != nil {
		d.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"m.upload.size": result.MaxUploadBytes})
}

func (d MatrixMediaDeps) fail(w http.ResponseWriter, err error) {
	var remote *matrixCoreFailure
	if errors.As(err, &remote) {
		if remote.retryAfter != "" {
			w.Header().Set("Retry-After", remote.retryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(remote.status)
		_, _ = w.Write(remote.body) // The response is committed; a failed write is the client's disconnect.
		return
	}
	status, code := http.StatusInternalServerError, "M_UNKNOWN"
	switch {
	case errors.Is(err, fileverdict.ErrDenied), errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrForbidden):
		status, code = http.StatusNotFound, "M_NOT_FOUND"
	case errors.Is(err, app.ErrInvalidUploadToken), errors.Is(err, app.ErrFileMIME), errors.Is(err, app.ErrFileQuota):
		status, code = http.StatusForbidden, "M_FORBIDDEN"
	case errors.Is(err, app.ErrFileSize), errors.Is(err, app.ErrImagePixelBudget):
		status, code = http.StatusRequestEntityTooLarge, "M_TOO_LARGE"
	case errors.Is(err, app.ErrUploadStalled):
		status = http.StatusRequestTimeout
	case errors.Is(err, app.ErrImagingUnavailable):
		status, code = http.StatusNotImplemented, "M_UNRECOGNIZED"
	case errors.Is(err, domain.ErrInvalid):
		status, code = http.StatusBadRequest, "M_INVALID_PARAM"
	default:
		d.Logger.Error("Matrix media request failed", zap.Error(err))
	}
	writeJSON(w, status, map[string]string{"errcode": code, "error": http.StatusText(status)})
}
