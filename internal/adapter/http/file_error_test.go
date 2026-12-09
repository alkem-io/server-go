package http

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestFileErrorProtocolPreservesIngestFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"pixel", app.ErrImagePixelBudget, 413, "image_pixel_limit"},
		{"body", &http.MaxBytesError{Limit: 10}, 413, "file_size_limit"},
		{"stream", &net.DNSError{IsTimeout: true}, 408, "upload_stalled"},
		{"mime", app.ErrFileMIME, 415, "file_mime_not_allowed"},
		{"quota", app.ErrFileQuota, 409, "storage_quota_exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("staging: %w", tc.err)
			first, second := httptest.NewRecorder(), httptest.NewRecorder()
			for _, response := range []*httptest.ResponseRecorder{first, second} {
				require.Equal(t, tc.status, WriteFileError(response, err))
				require.Equal(t, tc.status, response.Code)
				id := response.Header().Get("X-Error-ID")
				require.NoError(t, uuid.Validate(id))
				require.JSONEq(t, `{"error":"`+tc.code+`","errorId":"`+id+`"}`, response.Body.String())
			}
			require.NotEqual(t, first.Header().Get("X-Error-ID"), second.Header().Get("X-Error-ID"))
		})
	}
}

func TestWriteFileErrorDefaultsToAnInternalFailure(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("decode: %w", app.ErrImageProcessing), 422, "image_processing_failed"},
		{app.ErrUploadStalled, 408, "upload_stalled"},
		{app.ErrNoStorageTarget, 503, "storage_unavailable"},
		{app.ErrStageDeadline, 409, "stage_deadline_exceeded"},
		{fmt.Errorf("database gone"), 500, "upload_failed"},
	} {
		recorder := httptest.NewRecorder()
		require.Equal(t, tc.status, WriteFileError(recorder, tc.err))
		require.Equal(t, tc.status, recorder.Code)
		id := recorder.Header().Get("X-Error-ID")
		require.NoError(t, uuid.Validate(id))
		require.JSONEq(t, `{"error":"`+tc.code+`","errorId":"`+id+`"}`, recorder.Body.String())
	}
}
