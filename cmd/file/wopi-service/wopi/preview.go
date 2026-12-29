package wopi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"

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

// previewQueue holds every pending refresh until a renderer takes it; ready wakes one idle renderer.
type previewQueue struct {
	mu      sync.Mutex
	pending []previewRequest
	ready   chan struct{}
}

func newPreviewQueue() *previewQueue { return &previewQueue{ready: make(chan struct{}, 1)} }

func (q *previewQueue) push(request previewRequest) {
	q.mu.Lock()
	q.pending = append(q.pending, request)
	q.mu.Unlock()
	q.wake()
}

// pop takes the oldest pending refresh and wakes another renderer while more remain.
func (q *previewQueue) pop() (previewRequest, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) == 0 {
		return previewRequest{}, false
	}
	request := q.pending[0]
	q.pending = q.pending[1:]
	if len(q.pending) > 0 {
		q.wake()
	}
	return request, true
}

func (q *previewQueue) wake() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

// SchedulePreview accepts work IDs from trusted callers. Preview reads use the ordinary file route.
func (s *Service) SchedulePreview(document, file uuid.UUID) {
	s.previews.push(previewRequest{document: document, file: file})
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

// renderPreviews reads only committed saves. A failed render leaves the previous preview intact.
func renderPreviews(ctx context.Context, pending *previewQueue, refresh func(context.Context, previewRequest) error, logger *zap.Logger) {
	for ctx.Err() == nil {
		request, ok := pending.pop()
		if !ok {
			select {
			case <-ctx.Done():
			case <-pending.ready:
			}
			continue
		}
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
