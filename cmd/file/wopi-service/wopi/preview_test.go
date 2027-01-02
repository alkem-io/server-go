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

	"github.com/alkem-io/server-go/internal/config"
)

// dispatching starts a dispatcher on a service and returns the channel renderers read and the dispatcher's stop.
func dispatching(t *testing.T, service *Service) (chan previewRequest, context.CancelFunc) {
	t.Helper()
	service.previews, service.stopped = make(chan previewRequest), make(chan struct{})
	work := make(chan previewRequest)
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	go dispatchPreviews(ctx, service.previews, work, service.stopped)
	return work, stop
}

func TestPreviewAdmissionRefusesOnlyInvalidIDs(t *testing.T) {
	service := &Service{logger: zap.NewNop()}
	work, _ := dispatching(t, service)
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
	require.Equal(t, previewRequest{document: first}, <-work)
}

// TestPreviewQueueKeepsEveryRefreshWhileRenderingIsBlocked: far more refreshes than the removed 8-slot queue held are
// accepted while both renderers are busy, and every one renders once they are free.
func TestPreviewQueueKeepsEveryRefreshWhileRenderingIsBlocked(t *testing.T) {
	service := &Service{logger: zap.NewNop()}
	work, stop := dispatching(t, service)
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
		go renderPreviews(ctx, work, refresh, zap.NewNop())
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

	// once the dispatcher has ended a caller is not held: the refresh is dropped with the process
	stop()
	<-service.stopped
	service.SchedulePreview(uuid.New(), uuid.Nil)
}

// Start returns while Collabora accepts the discovery request and never answers: priming the cache does not hold the
// file service's startup, which binds its listeners only after Start returns.
func TestStartDoesNotWaitForASilentCollabora(t *testing.T) {
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(silent.Close)
	service := New(Deps{Config: config.WOPI{CollaboraURL: silent.URL, ContributionWindow: time.Minute}, Logger: zap.NewNop()})
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	started := make(chan struct{})
	go func() {
		service.Start(ctx)
		close(started)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("Start waited for a Collabora that never answers")
	}
}
