package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/file/trust-gateway/alkemio"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// maxSigningPDF is the gateway's PDF limit (docs/trust-gateway-api.md:39), its HTTP handler's, which the in-process start passes by.
const maxSigningPDF = 20 << 20

// signatureRoutes are core's two signing calls, made only after their intents' checks and served as the one system actor;
// without a signer both answer 503.
func signatureRoutes(internal chi.Router, h *legacyHandler, pdfs *app.DocumentPDFService, signer *alkemio.Signer) {
	serve := func(answer func(ctx context.Context, id uuid.UUID, body io.Reader) (any, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			ctx := h.asSystem(r)
			out, err := any(nil), fmt.Errorf("no signer: %w", domain.ErrUnavailable)
			if signer != nil {
				err = domain.ErrNotFound
				if id, parsed := uuid.Parse(chi.URLParam(r, "id")); parsed == nil {
					out, err = answer(ctx, id, r.Body)
				}
			}
			if err != nil {
				pdfFailure(ctx, w, err)
				return
			}
			writeJSON(w, out)
		}
	}
	internal.Post("/internal/document/{id}/signature", serve(func(ctx context.Context, id uuid.UUID, body io.Reader) (any, error) {
		var start app.SigningStart
		if err := json.NewDecoder(body).Decode(&start); err != nil {
			return nil, err
		}
		return h.startSigning(ctx, pdfs, signer, id, start)
	}))
	internal.Post("/internal/file/{id}/verification", serve(func(ctx context.Context, id uuid.UUID, _ io.Reader) (any, error) {
		file, content, err := h.download.OpenInternalFile(ctx, id, nil)
		if err != nil {
			return nil, err
		}
		defer func() { _ = content.Close() }()
		pdf, err := io.ReadAll(app.NewVerifiedFileReader(content, file.Hash, file.Size)) // a warm cache hit is not checked by its open
		if err != nil {
			return nil, err
		}
		integrity, reasons, err := signer.Verify(pdf)
		return map[string]any{"integrity": integrity, "reasons": reasons}, err
	}))
}

// startSigning renders the document by its kind's one path, stores it as the signer's temporary preview and starts the journey
// on those bytes; a preview whose start fails is taken by the removal of never-attached files.
func (h *legacyHandler) startSigning(ctx context.Context, pdfs *app.DocumentPDFService, signer *alkemio.Signer, document uuid.UUID,
	start app.SigningStart,
) (journey app.SigningJourney, err error) {
	rendered, stored, err := pdfs.Render(ctx, document)
	if err != nil {
		return journey, err
	}
	defer func() { _ = rendered.Close() }()
	pdf, err := io.ReadAll(io.LimitReader(rendered, maxSigningPDF+1))
	if err != nil {
		return journey, err
	}
	if len(pdf) > maxSigningPDF {
		return journey, &app.ValidationError{Message: "Signing supports PDFs of at most 20 MiB", Cause: app.ErrValidation}
	}
	if stored {
		if err := checkStoredSigningPDF(ctx, pdf); err != nil {
			return journey, err
		}
	}
	stage, err := h.ingest.StageTrustedFile(ctx, bytes.NewReader(pdf), "application/pdf", true)
	if err != nil {
		return journey, err
	}
	defer func() { _ = stage.Discard() }()
	preview, err := h.store.CreateLegacyFile(ctx, postgres.LegacyCreateFile{Bucket: start.Bucket, Creator: &start.Creator,
		Name: "signing-preview.pdf", Temporary: true}, stage)
	if errors.Is(err, app.ErrFileQuota) {
		err = &app.ValidationError{Message: "QUOTA_EXCEEDED", Cause: err} // as the GraphQL boundary names it
	}
	if err != nil {
		return journey, err
	}
	journey.Preview, journey.Size = preview.ID, preview.Size
	journey.RedirectURL, journey.ExpiresAt, err = signer.Start(start, preview.ID, pdf)
	return journey, err
}
