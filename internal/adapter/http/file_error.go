package http

import (
	"errors"
	"net"
	"net/http"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

const fileQuotaErrorCode = "storage_quota_exceeded"

// fileErrorCodes is checked in order: the first sentinel the error wraps decides its status and code.
var fileErrorCodes = []struct {
	err    error
	status int
	code   string
}{
	{app.ErrDelegationUnsupported, http.StatusForbidden, "DELEGATION_UNSUPPORTED"},
	{app.ErrImagePixelBudget, http.StatusRequestEntityTooLarge, "image_pixel_limit"},
	{app.ErrImageProcessing, http.StatusUnprocessableEntity, "image_processing_failed"},
	{app.ErrUploadStalled, http.StatusRequestTimeout, "upload_stalled"},
	{app.ErrNoStorageTarget, http.StatusServiceUnavailable, "storage_unavailable"},
	{app.ErrFileSize, http.StatusRequestEntityTooLarge, "file_size_limit"},
	{app.ErrFileMIME, http.StatusUnsupportedMediaType, "file_mime_not_allowed"},
	{domain.ErrInvalid, http.StatusBadRequest, "invalid_upload"},
	{app.ErrStageDeadline, http.StatusConflict, "stage_deadline_exceeded"},
	{app.ErrContentEmpty, http.StatusBadRequest, "empty_content"},
	{app.ErrDocumentLocked, http.StatusConflict, "document_locked"},
	{domain.ErrConflict, http.StatusConflict, "conflict"},
	{app.ErrFileQuota, http.StatusConflict, fileQuotaErrorCode},
	{domain.ErrForbidden, http.StatusForbidden, "forbidden"},
	{domain.ErrNotFound, http.StatusNotFound, "not_found"},
}

func mapFileError(err error) (int, string) {
	var overLimit *http.MaxBytesError
	var networkError net.Error
	if errors.As(err, &overLimit) {
		return http.StatusRequestEntityTooLarge, "file_size_limit"
	}
	for _, entry := range fileErrorCodes {
		if errors.Is(err, entry.err) {
			return entry.status, entry.code
		}
	}
	if errors.As(err, &networkError) && networkError.Timeout() {
		return http.StatusRequestTimeout, "upload_stalled"
	}
	return http.StatusInternalServerError, "upload_failed"
}

// WriteFileError answers a failed upload or ingest with its mapped status and code.
func WriteFileError(w http.ResponseWriter, err error) int {
	status, code := mapFileError(err)
	writeError(w, status, code)
	return status
}
