package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestCoreMatrixMediaRejectsUnboundIntentsAndReportsVerifiableLimits(t *testing.T) {
	ctx := t.Context()
	signer, verifier := matrixMediaCodecs(t)
	uploader, bucket, file := uuid.New(), uuid.New(), uuid.New()
	const maxSize = 50 << 20
	repo := &matrixMediaCoreRepo{limits: app.FileBucketLimits{MaxSize: maxSize, AllowedMIME: []string{"application/pdf"}},
		policy: app.UploadAuthorization{Bucket: bucket, BucketMax: 15 << 20, Readable: true, Writable: true},
		file:   file}
	actor := app.ActorContext{Requester: uploader, Effective: uploader, Authentication: app.SessionInfo{Authenticated: true}}
	authenticate := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(app.WithActor(r.Context(), actor)))
		})
	}
	const origin = "matrix.test"
	ids := matrixclient.MatrixIDs{Server: origin}
	router := chi.NewRouter()
	matrixclient.CoreMediaRoutes{
		Service: &app.MatrixMediaService{Repository: repo, Verifier: verifier,
			Uploads: &app.UploadService{Repository: repo, Signer: signer, MaxFileSize: 15 << 20}},
		IDs: ids, Logger: zap.NewNop(), MaxRequestBytes: 4096,
	}.Mount(router, authenticate)
	call := func(endpoint, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/matrix/media/"+endpoint, strings.NewReader(body))
		reply := httptest.NewRecorder()
		router.ServeHTTP(reply, request)
		return reply
	}
	expectError := func(endpoint, body string, status int, code string) {
		t.Helper()
		got := call(endpoint, body)
		require.Equal(t, status, got.Code, got.Body.String())
		require.Contains(t, got.Body.String(), code)
	}
	actor.Authentication.Authenticated = false
	expectError("config", "", http.StatusUnauthorized, "M_MISSING_TOKEN")
	actor.Authentication.Authenticated = true
	expectError("admit", `{"mime":"application/pdf","size":52428801}`, 413, "M_TOO_LARGE")
	expectError("admit", `{"mime":"application/pdf","size":-1}`, 400, "M_INVALID_PARAM")
	expectError("admit", `{"mime":"image/png","size":4}`, 400, "M_INVALID_PARAM")
	actor.Requester = uuid.New()
	expectError("admit", `{"mime":"application/pdf","size":4}`, 403, "M_FORBIDDEN")
	actor.Requester = uploader
	quota := int64(3)
	repo.policy.Quota = &quota
	expectError("admit", `{"mime":"application/pdf","size":4}`, 400, "M_INVALID_PARAM")
	repo.policy.Quota = nil
	expectError("admit", `{"mime":"application/pdf","size":4,"room_id":"x"}`, 400, "M_BAD_JSON")
	expectError("admit", strings.Repeat(" ", 4097), 413, "M_TOO_LARGE")
	repo.limitErr = domain.ErrNotFound
	expectError("admit", `{"mime":"application/pdf","size":4}`, 404, "M_NOT_FOUND")
	expectError("config", "", 404, "M_NOT_FOUND")
	repo.limitErr = nil
	got := call("config", "")
	require.Equal(t, 200, got.Code)
	require.JSONEq(t, `{"max_upload_bytes":52428800}`, got.Body.String())
	got = call("admit", `{"mime":"application/pdf","size":52428800}`)
	require.Equal(t, 200, got.Code, got.Body.String())
	var admission app.MatrixUploadAdmission
	require.NoError(t, json.Unmarshal(got.Body.Bytes(), &admission))
	claims, err := verifier.VerifyUpload(ctx, admission.Intent, time.Now())
	require.NoError(t, err)
	require.Equal(t, app.MatrixUploadPurpose, claims.Purpose)
	require.Equal(t, int64(maxSize), claims.MaxSize)
	require.Equal(t, uploader, claims.Requester)
	require.Equal(t, uploader, claims.Effective)
	require.Equal(t, uploader, claims.Attributed)
	require.Equal(t, uploader, claims.Owner)
	require.Equal(t, bucket, claims.Bucket)

	file = claims.FileID
	repo.file = file
	complete := func(token string) string { return `{"intent":"` + token + `","file_id":"` + file.String() + `"}` }
	expectError("complete", `{"intent":"invalid","file_id":"bad"}`, 400, "M_BAD_JSON")
	expectError("complete", complete("broken-intent"), 403, "M_FORBIDDEN")
	for _, change := range []func(*app.UploadClaims){
		func(c *app.UploadClaims) { c.Purpose = "" },
		func(c *app.UploadClaims) { c.Requester = uuid.New() },
		func(c *app.UploadClaims) { c.Effective = uuid.New() },
		func(c *app.UploadClaims) { c.Owner = uuid.New() },
	} {
		refused := claims
		change(&refused)
		token, err := signer.SignUpload(ctx, refused, time.Now())
		require.NoError(t, err)
		expectError("complete", complete(token), 403, "M_FORBIDDEN")
	}
	require.Zero(t, repo.completed)
	repo.completeErr = domain.ErrForbidden
	expectError("complete", complete(admission.Intent), 403, "M_FORBIDDEN")
	require.Zero(t, repo.completed)
	repo.completeErr = nil
	got = call("complete", complete(admission.Intent))
	require.Equal(t, 200, got.Code, got.Body.String())
	require.JSONEq(t, `{"content_uri":"`+ids.Media(claims.FileID)+`"}`, got.Body.String())
	require.Equal(t, 1, repo.completed)

	expectError("read", `{"server_name":"matrix.test","media_id":false}`, 400, "M_BAD_JSON")
	expectError("read", `{"server_name":"matrix.test","media_id":"not-a-locator"}`, 404, "M_NOT_FOUND")
	expectError("read", `{"server_name":"remote.test","media_id":"`+claims.FileID.String()+`"}`, 404, "M_NOT_FOUND")
	require.Equal(t, uuid.Nil, repo.readLocator)
	got = call("read", `{"server_name":"matrix.test","media_id":"`+claims.FileID.String()+`"}`)
	require.Equal(t, 200, got.Code, got.Body.String())
	require.Equal(t, claims.FileID, repo.readLocator)
	require.JSONEq(t, `{"file_id":"`+file.String()+`","can_read":true}`, got.Body.String())
}

type matrixMediaCoreRepo struct {
	app.ActorDelegationRepository // The staged action uses the Matrix session actor.
	limits                        app.FileBucketLimits
	limitErr, completeErr         error
	policy                        app.UploadAuthorization
	file, readLocator             uuid.UUID
	completed                     int
}

func (r *matrixMediaCoreRepo) MessageMediaLimits(context.Context) (app.FileBucketLimits, error) {
	return r.limits, r.limitErr
}

func (r *matrixMediaCoreRepo) UploadAuthorization(context.Context, uuid.UUID, string, bool) (app.UploadAuthorization, error) {
	return r.policy, nil
}

func (r *matrixMediaCoreRepo) DocumentUploadTarget(context.Context, uuid.UUID, string) (app.DocumentUploadTarget, error) {
	return app.DocumentUploadTarget{}, domain.ErrNotFound
}

func (r *matrixMediaCoreRepo) ReadMatrixMedia(_ context.Context, locator uuid.UUID) (fileverdict.MatrixRead, error) {
	r.readLocator = locator
	return fileverdict.MatrixRead{FileID: r.file, CanRead: true}, nil
}

func (r *matrixMediaCoreRepo) CompleteMatrixUpload(_ context.Context, _ app.UploadClaims, file uuid.UUID, _ string) error {
	if r.completeErr != nil {
		return r.completeErr
	}
	if file != r.file {
		return domain.ErrNotFound
	}
	r.completed++
	return nil
}
