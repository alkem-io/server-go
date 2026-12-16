package wopi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/adapter/outbound/collabora"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type previewRequest struct {
	document, file uuid.UUID
	onlyMissing    bool
}

// SchedulePreview accepts work IDs from trusted callers. Preview reads use the ordinary file route.
func (s *Service) SchedulePreview(document, file uuid.UUID) bool {
	select {
	case s.previews <- previewRequest{document: document, file: file}:
		return true
	default:
		s.logger.Warn("Office preview refresh queue is full", zap.Stringer("document_id", document), zap.Stringer("file_id", file))
		return false
	}
}

func (s *Service) SchedulePreviewRequest(w http.ResponseWriter, r *http.Request) {
	document, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil || document == uuid.Nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if !s.SchedulePreview(document, uuid.Nil) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// RepairPreview renders a missing preview synchronously for startup's repair pass.
func (s *Service) RepairPreview(ctx context.Context, document uuid.UUID) error {
	return s.refreshPreview(ctx, previewRequest{document: document, onlyMissing: true})
}

// OfficePDF converts an Office document's content to PDF through Collabora, its part named by the content's MIME as the
// thumbnail call names it.
func (s *Service) OfficePDF(ctx context.Context, mime string, content io.Reader) (io.ReadCloser, error) {
	extension, err := model.PreviewExtension(mime)
	if err != nil {
		return nil, err
	}
	return s.collabora.ConvertToPDF(ctx, extension, content)
}

func previewRefresher(previews *app.OfficePreviewService, renderer *collabora.ThumbnailClient) func(context.Context, previewRequest) error {
	render := func(ctx context.Context, mime string, source io.Reader) (io.ReadCloser, error) {
		extension, err := model.PreviewExtension(mime)
		if err != nil {
			return nil, err
		}
		return renderer.Render(ctx, extension, source)
	}
	return func(ctx context.Context, request previewRequest) error {
		run, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		return previews.Refresh(run, request.document, request.file, request.onlyMissing, render)
	}
}

// renderPreviews reads only committed saves. A failed render leaves the previous preview intact.
func renderPreviews(ctx context.Context, pending <-chan previewRequest, refresh func(context.Context, previewRequest) error, logger *zap.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case request := <-pending:
			err := refresh(ctx, request)
			switch {
			case err == nil || ctx.Err() != nil:
			case errors.Is(err, domain.ErrConflict):
				logger.Info("Office preview render discarded: the content, preview or preview settings changed during the render",
					zap.Stringer("document_id", request.document), zap.Stringer("file_id", request.file))
			default:
				logger.Warn("Office preview refresh failed", zap.Stringer("document_id", request.document), zap.Stringer("file_id", request.file), zap.Error(err))
			}
		}
	}
}
