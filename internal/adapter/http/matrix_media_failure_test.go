package http

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
)

func TestMatrixMediaPropagatesTransportAndAuthorizationFailures(t *testing.T) {
	var mode atomic.Value
	mode.Store("bad-json")
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch mode.Load().(string) {
		case "bad-json":
			_, _ = io.WriteString(w, `{"unexpected":"private detail"`)
		case "truncated":
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "partial")
		case "missing":
			w.Header().Add("Set-Cookie", "renewed=1; Secure")
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"errcode":"M_UNKNOWN_TOKEN","error":"invalid credential"}`)
		default:
			t.Errorf("unknown test mode")
		}
	}))
	startCoreH2C(t, server)
	defer server.Close()
	client, err := NewFileCoreClient(server.URL, time.Second)
	require.NoError(t, err)
	defer client.Close()
	for _, testMode := range []string{"bad-json", "truncated", "missing"} {
		t.Run(testMode, func(t *testing.T) {
			mode.Store(testMode)
			credentials := fileverdict.MatrixRequest{}
			_, err := client.CheckMatrixMedia(t.Context(), credentials)
			require.Error(t, err)
			admitted, err := client.MatrixMediaUploadAdmit(t.Context(), credentials, "application/pdf", 10)
			require.Error(t, err)
			require.Empty(t, admitted.Intent)
			complete, err := client.MatrixMediaUploadComplete(t.Context(), credentials, "intent", uuid.New())
			require.Error(t, err)
			require.Empty(t, complete.ContentURI)
			configuration, err := client.MatrixMediaConfig(t.Context(), credentials)
			require.Error(t, err)
			require.Zero(t, configuration.MaxUploadBytes)
		})
	}
	// Core verdict failures preserve Matrix status and retry metadata through File.
	verdicts, err := fileverdict.NewCoreVerdictClient(client)
	require.NoError(t, err)
	_, verifier := matrixMediaCodecs(t)
	deps := MatrixMediaDeps{
		Download: &app.FileDownloadService{Verdicts: verdicts}, Core: client,
		Ingest: &app.FileIngestService{}, UploadVerifier: verifier,
		UploadBody: keepMatrixUploadBody, Boundary: matrixclient.BearerBoundary(), Logger: zap.NewNop(),
	}
	router := chi.NewRouter()
	require.NoError(t, MatrixMediaRoutes(router, deps))
	mode.Store("missing")
	for _, path := range []string{"/_matrix/client/v1/media/config", "/_matrix/client/v1/media/download/alkemio.test/" + uuid.NewString()} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		require.Equal(t, 401, response.Code, response.Body.String())
		require.Equal(t, "3", response.Header().Get("Retry-After"))
		require.Empty(t, response.Header().Values("Set-Cookie"))
	}
	for _, path := range []string{"/_matrix/client/v1/media/download/%25/anything", "/_matrix/client/v1/media/download/alkemio.test/%25"} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		require.Equal(t, 404, response.Code, response.Body.String())
	}
	mode.Store("bad-json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/_matrix/client/v1/media/config", nil))
	require.Equal(t, 500, response.Code)
	require.NotContains(t, response.Body.String(), "private detail")
	for _, drop := range []func(*MatrixMediaDeps){
		func(d *MatrixMediaDeps) { d.Download = nil },
		func(d *MatrixMediaDeps) { d.Core = nil },
		func(d *MatrixMediaDeps) { d.Ingest = nil },
		func(d *MatrixMediaDeps) { d.UploadVerifier = nil },
		func(d *MatrixMediaDeps) { d.UploadBody = nil },
	} {
		invalid := deps
		drop(&invalid)
		require.Error(t, MatrixMediaRoutes(chi.NewRouter(), invalid))
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = client.MatrixMediaConfig(cancelled, fileverdict.MatrixRequest{})
	require.ErrorIs(t, err, context.Canceled)
}
