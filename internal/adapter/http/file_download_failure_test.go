package http_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/domain"
)

type fixedVerdict struct {
	fileverdict.Transport
	err error
}

func (v fixedVerdict) CheckFile(context.Context, fileverdict.FileRequest) error { return v.err }

type failingDownloads struct{ err error }

func (d failingDownloads) DownloadFile(context.Context, uuid.UUID, app.FileAccessRequest, *[32]byte) (app.FileDownload, error) {
	return app.FileDownload{}, d.err
}

func (d failingDownloads) MediaReference(context.Context, string) ([]app.MediaReference, error) {
	return nil, d.err
}

type failingCache struct{ err error }

func (c failingCache) Open(context.Context, app.Blob, []app.BlobStorage) (app.BlobReader, error) {
	return nil, c.err
}

// TestFileDownloadNamesEachFailure: a denial is the one masked 403 and never stands in for an outage; core's named
// refusals keep their 400 codes; core unavailable is 503; an authorized file whose bytes every target reports absent is
// 404; any other storage or database failure is a logged 500.
func TestFileDownloadNamesEachFailure(t *testing.T) {
	storageOutage := fmt.Errorf("read blob: %w", errors.Join(fmt.Errorf("open: %w", errors.New("nfs stale handle"))))
	for name, tc := range map[string]struct {
		verdict, download, cache error
		status                   int
		code                     string
		logged                   bool
	}{
		"core denies":               {verdict: &app.FileCoreFailure{Status: http.StatusForbidden, Detail: app.FileCoreError{Code: "FORBIDDEN"}}, status: 403, code: "file_access_denied"},
		"core says not allowed":     {verdict: domain.ErrForbidden, status: 403, code: "file_access_denied"},
		"core invalid occurrence":   {verdict: &app.FileCoreFailure{Status: http.StatusBadRequest, Detail: app.FileCoreError{Code: "INVALID"}}, status: 400, code: "invalid_file_occurrence"},
		"core ambiguous":            {verdict: &app.FileCoreFailure{Status: http.StatusConflict, Detail: app.FileCoreError{Code: "AMBIGUOUS_OCCURRENCE"}}, status: 400, code: "ambiguous_file_occurrence"},
		"core unavailable":          {verdict: &app.FileCoreFailure{Status: http.StatusServiceUnavailable, Detail: app.FileCoreError{Code: "UNAVAILABLE"}}, status: 503, code: "core_unavailable"},
		"core unreachable":          {verdict: fmt.Errorf("core file request: %w", errors.New("connection refused")), status: 503, code: "core_unavailable"},
		"file row absent or purged": {download: domain.ErrNotFound, status: 404, code: "not_found"},
		"occurrence ambiguous here": {download: app.ErrFileOccurrenceAmbiguous, status: 400, code: "ambiguous_file_occurrence"},
		"object absent everywhere":  {cache: fmt.Errorf("read blob: %w", app.ErrBlobMissing), status: 404, code: "not_found"},
		"storage outage":            {cache: storageOutage, status: 500, code: "file_unavailable", logged: true},
		"database failure":          {download: errors.New("connection reset"), status: 500, code: "file_unavailable", logged: true},
	} {
		t.Run(name, func(t *testing.T) {
			verdicts, err := fileverdict.NewCoreVerdictClient(fixedVerdict{err: tc.verdict})
			require.NoError(t, err)
			core, logs := observer.New(zap.ErrorLevel)
			router := chi.NewRouter()
			httpadapter.FileDownloadRoutes(router, &app.FileDownloadService{Verdicts: verdicts,
				Repository: failingDownloads{err: tc.download}, Cache: failingCache{err: tc.cache}}, zap.New(core))
			response := httptest.NewRecorder()
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/files/"+uuid.NewString(), nil)
			request.Header.Set(middleware.ForwardedActorIDHeader, uuid.Nil.String())
			router.ServeHTTP(response, request)
			require.Equal(t, tc.status, response.Code)
			var body struct{ Error string }
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body), response.Body.String())
			require.Contains(t, response.Body.String(), tc.code)
			require.Equal(t, tc.logged, logs.FilterMessage("file download failed").Len() == 1)
		})
	}
}

// TestByReferenceNamesALookupFailure: a ledger failure resolving the media id is a logged 500, never a denial or an absence.
func TestByReferenceNamesALookupFailure(t *testing.T) {
	verdicts, err := fileverdict.NewCoreVerdictClient(fixedVerdict{})
	require.NoError(t, err)
	core, logs := observer.New(zap.ErrorLevel)
	router := chi.NewRouter()
	httpadapter.FileDownloadRoutes(router, &app.FileDownloadService{Verdicts: verdicts, Repository: failingDownloads{err: errors.New("connection reset")}},
		zap.New(core))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/private/rest/storage/file/by-reference?bucketId="+uuid.NewString()+"&ref=media", nil))
	require.Equal(t, http.StatusInternalServerError, response.Code)
	require.Equal(t, 1, logs.FilterMessage("file download failed").Len())
}
