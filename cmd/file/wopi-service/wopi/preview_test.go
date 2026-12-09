package wopi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestPreviewAdmissionBoundsPendingRenders(t *testing.T) {
	service := &Service{logger: zap.NewNop(), previews: make(chan previewRequest, 1)}
	router := chi.NewRouter()
	const route = "/internal/wopi/documents/"
	router.Post(route+"{id}/refresh-preview", service.SchedulePreviewRequest)
	first := uuid.New()
	for _, test := range []struct {
		id   string
		want int
	}{{"invalid", http.StatusBadRequest}, {uuid.Nil.String(), http.StatusBadRequest},
		{first.String(), http.StatusAccepted}, {uuid.NewString(), http.StatusServiceUnavailable}} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, route+test.id+"/refresh-preview", nil))
		require.Equal(t, test.want, response.Code)
	}
	require.Equal(t, previewRequest{document: first}, <-service.previews)
}
