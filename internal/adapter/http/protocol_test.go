package http

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
)

func TestCoreOriginAndDownloadIdentity(t *testing.T) {
	for _, origin := range []string{"%", "https://core.example", "http://user:secret@core.example", "http://core.example/private", "http://core.example?token=secret", "http://core.example#fragment", "http:"} {
		client, err := NewFileCoreClient(origin, time.Second)
		require.Error(t, err, origin)
		require.Nil(t, client)
	}
	client, err := NewFileCoreClient("http://core.example", 0)
	require.Error(t, err)
	require.Nil(t, client)
	var calls atomic.Int32
	core := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); w.WriteHeader(http.StatusForbidden) }))
	startCoreH2C(t, core)
	defer core.Close()
	client, err = NewFileCoreClient(core.URL, time.Second)
	require.NoError(t, err)
	defer client.Close()
	verdicts, err := fileverdict.NewCoreVerdictClient(client)
	require.NoError(t, err)
	router := chi.NewRouter()
	FileDownloadRoutes(router, &app.FileDownloadService{Verdicts: verdicts}, zap.NewNop())
	for _, example := range []struct {
		path   string
		status int
		code   string
	}{
		{"/api/files/not-a-uuid", 404, "not_found"},
		{"/api/files/" + uuid.NewString() + "?owner=bad&slot=content", 400, "invalid_file_occurrence"},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, example.path, nil))
		require.Equal(t, example.status, response.Code, response.Body.String())
		require.Contains(t, response.Body.String(), example.code)
	}
	require.Zero(t, calls.Load(), "malformed identifiers must not forward credentials to core")
}
