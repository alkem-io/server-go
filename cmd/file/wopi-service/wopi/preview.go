package wopi

import (
	"context"
	"errors"
	"fmt"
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

// dispatchPreviews holds every refresh until a renderer takes it, oldest first: none is refused or dropped, and no lock is
// needed because this goroutine alone owns the pending ids. It closes stopped when ctx ends.
func dispatchPreviews(ctx context.Context, in <-chan previewRequest, out chan<- previewRequest, stopped chan<- struct{}) {
	defer close(stopped)
	var pending []previewRequest
	for {
		var send chan<- previewRequest // nil, never ready, while nothing is pending
		var next previewRequest
		if len(pending) > 0 {
			send, next = out, pending[0]
		}
		select {
		case <-ctx.Done():
			return
		case request := <-in:
			pending = append(pending, request)
		case send <- next:
			pending = pending[1:]
		}
	}
}

// SchedulePreview accepts work IDs from trusted callers. Preview reads use the ordinary file route.
func (s *Service) SchedulePreview(document, file uuid.UUID) {
	select {
	case s.previews <- previewRequest{document: document, file: file}:
	case <-s.stopped:
	}
}

func (s *Service) SchedulePreviewRequest(w http.ResponseWriter, r *http.Request) {
	document, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil || document == uuid.Nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.SchedulePreview(document, uuid.Nil)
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
		return previews.Refresh(ctx, request.document, request.file, request.onlyMissing, render)
	}
}

// boundedRefresh ends one refresh, its render included, at bound, and so frees the renderer a Collabora that never answers
// would hold. bound is app.BlobObjectTimeout, the bound of one object's copy or fetch: the maintainer's decision
// (2027-01-02) for the Office preview render. The refresh then fails like any failed render: the previous preview stays, and
// the next save or the recovery sweep draws it again.
func boundedRefresh(refresh func(context.Context, previewRequest) error, bound time.Duration) func(context.Context, previewRequest) error {
	return func(ctx context.Context, request previewRequest) error {
		bounded, cancel := context.WithTimeout(ctx, bound)
		defer cancel()
		err := refresh(bounded, request)
		if err != nil && ctx.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("the render ended at its bound of %s (app.BlobObjectTimeout): %w", bound, err)
		}
		return err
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
