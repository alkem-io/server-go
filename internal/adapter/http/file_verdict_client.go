package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
)

var _ fileverdict.Transport = (*FileCoreClient)(nil)

func (c *FileCoreClient) CheckFile(ctx context.Context, request fileverdict.FileRequest) error {
	return c.FileAccess(ctx, request.FileID, app.FileAccessRequest{Owner: request.Owner, Slot: request.Slot}, request.Actor)
}

type matrixCoreFailure struct {
	status     int
	body       []byte
	retryAfter string
}

func (e *matrixCoreFailure) Error() string {
	return fmt.Sprintf("core Matrix verdict: HTTP %d", e.status)
}

func (c *FileCoreClient) CheckMatrixMedia(ctx context.Context, request fileverdict.MatrixRequest) (fileverdict.MatrixRead, error) {
	body, err := c.matrixCall(ctx, request, "read", struct {
		ServerName string `json:"server_name"`
		MediaID    string `json:"media_id"`
	}{request.ServerName, request.MediaID})
	if err != nil {
		return fileverdict.MatrixRead{}, err
	}
	var result fileverdict.MatrixRead
	if err := json.Unmarshal(body, &result); err != nil {
		return result, err
	}
	return result, nil
}

func (c *FileCoreClient) matrixCall(ctx context.Context, request fileverdict.MatrixRequest, operation string, input any) ([]byte, error) {
	headers := make(http.Header)
	headers.Set(middleware.ForwardedActorHeader, request.ActorContext)
	body, responseHeaders, status, err := c.exchange(ctx, http.MethodPost, "/internal/matrix/media/"+operation, headers, input)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, &matrixCoreFailure{status: status, body: body, retryAfter: responseHeaders.Get("Retry-After")}
	}
	return body, nil
}

func (c *FileCoreClient) MatrixMediaUploadAdmit(ctx context.Context, credentials fileverdict.MatrixRequest, mime string, size int64) (app.MatrixUploadAdmission, error) {
	body, err := c.matrixCall(ctx, credentials, "admit", struct {
		MIME string `json:"mime"`
		Size int64  `json:"size"`
	}{mime, size})
	if err != nil {
		return app.MatrixUploadAdmission{}, err
	}
	var result app.MatrixUploadAdmission
	if err := json.Unmarshal(body, &result); err != nil {
		return result, err
	}
	return result, nil
}

func (c *FileCoreClient) MatrixMediaUploadComplete(ctx context.Context, credentials fileverdict.MatrixRequest, token string, file uuid.UUID) (app.MatrixUploadCompletion, error) {
	body, err := c.matrixCall(ctx, credentials, "complete", struct {
		Token  string    `json:"intent"`
		FileID uuid.UUID `json:"file_id"`
	}{token, file})
	if err != nil {
		return app.MatrixUploadCompletion{}, err
	}
	var result app.MatrixUploadCompletion
	if err := json.Unmarshal(body, &result); err != nil {
		return result, err
	}
	return result, nil
}

func (c *FileCoreClient) MatrixMediaConfig(ctx context.Context, credentials fileverdict.MatrixRequest) (app.MatrixMediaConfig, error) {
	body, err := c.matrixCall(ctx, credentials, "config", struct{}{})
	if err != nil {
		return app.MatrixMediaConfig{}, err
	}
	var result app.MatrixMediaConfig
	if err := json.Unmarshal(body, &result); err != nil {
		return result, err
	}
	return result, nil
}
