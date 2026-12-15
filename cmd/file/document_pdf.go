package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// documentDownloadRoute is a reader's PDF of a document of any kind as its forwarded actor, legacy's memo
// download: 401 without an actor, the PDF whole as a private attachment (memo.pdf.controller.ts:38-110).
func documentDownloadRoute(public chi.Router, pdfs *app.DocumentPDFService) {
	public.Get("/api/private/rest/document/{id}/pdf", func(w http.ResponseWriter, r *http.Request) {
		values := r.Header.Values(middleware.ForwardedActorIDHeader)
		actor, err := uuid.Nil, error(nil)
		if len(values) == 1 {
			actor, err = uuid.Parse(values[0])
		}
		if err != nil || actor == uuid.Nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ctx := app.WithActor(r.Context(), app.ActorContext{Requester: actor, Effective: actor})
		pdf, name, err := []byte(nil), "", domain.ErrNotFound
		if id, parsed := uuid.Parse(chi.URLParam(r, "id")); parsed == nil {
			pdf, name, err = pdfs.Download(ctx, id, time.Now())
		}
		if err != nil {
			pdfFailure(ctx, w, err)
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = io.Copy(w, bytes.NewReader(pdf))
	})
}

// pdfFailure is the download's and the signing routes' refusal: 422 the document's refusal with its message, 501 a kind with no path, 404
// unknown or unreadable, 503 with legacy's Retry-After a path or provider that cannot answer, its cause logged.
func pdfFailure(ctx context.Context, w http.ResponseWriter, err error) {
	var invalid *app.ValidationError
	var signing app.PDFSigningRefusal
	switch {
	case errors.As(err, &signing):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": string(signing), "message": signing.Error()})
	case errors.As(err, &invalid):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": invalid.Message})
	case errors.Is(err, app.ErrNoPDFPath):
		w.WriteHeader(http.StatusNotImplemented)
	case errors.Is(err, domain.ErrNotFound):
		w.WriteHeader(http.StatusNotFound)
	default:
		app.RequestLogger(ctx).Warn("document PDF or its signing unavailable", zap.Error(err))
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}
