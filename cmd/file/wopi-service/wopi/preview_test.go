package wopi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestPreviewAdmissionRefusesOnlyInvalidIDs(t *testing.T) {
	service := &Service{logger: zap.NewNop(), previews: newPreviewQueue()}
	router := chi.NewRouter()
	const route = "/internal/wopi/documents/"
	router.Post(route+"{id}/refresh-preview", service.SchedulePreviewRequest)
	first := uuid.New()
	for _, test := range []struct {
		id   string
		want int
	}{{"invalid", http.StatusBadRequest}, {uuid.Nil.String(), http.StatusBadRequest},
		{first.String(), http.StatusAccepted}, {uuid.NewString(), http.StatusAccepted}} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, route+test.id+"/refresh-preview", nil))
		require.Equal(t, test.want, response.Code)
	}
	request, ok := service.previews.pop()
	require.True(t, ok)
	require.Equal(t, previewRequest{document: first}, request)
}

// TestPreviewQueueKeepsEveryRefreshWhileRenderingIsBlocked: far more refreshes than the removed 8-slot queue held are
// accepted while both renderers are busy, and every one renders once they are free.
func TestPreviewQueueKeepsEveryRefreshWhileRenderingIsBlocked(t *testing.T) {
	queue := newPreviewQueue()
	service := &Service{logger: zap.NewNop(), previews: queue}
	release := make(chan struct{})
	var mu sync.Mutex
	rendered := map[uuid.UUID]int{}
	refresh := func(ctx context.Context, request previewRequest) error {
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		mu.Lock()
		rendered[request.document]++
		mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for range 2 {
		go renderPreviews(ctx, queue, refresh, zap.NewNop())
	}
	documents := make([]uuid.UUID, 100)
	for i := range documents {
		documents[i] = uuid.New()
		service.SchedulePreview(documents[i], uuid.Nil)
	}
	close(release)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(rendered) == len(documents)
	}, 10*time.Second, 10*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	for _, document := range documents {
		require.Equal(t, 1, rendered[document], "each refresh renders exactly once")
	}
}
