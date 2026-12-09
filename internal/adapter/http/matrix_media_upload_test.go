package http

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/domain"
)

type matrixRawUploadCase struct {
	name, query, mime, code      string
	session, chunked, reads      bool
	forbidden, wrongPurpose      bool
	unequalPair                  bool
	finishRefusal, publishDenied bool
	stalled                      bool
	maxSize                      int64
	status                       int
}

func TestMatrixRawUploadAdmitsBeforeReadingAndReturnsCompletedLocator(t *testing.T) {
	const pdf = "%PDF-1.7\n"
	for _, tc := range []matrixRawUploadCase{
		{name: "bearer", status: http.StatusOK, reads: true},
		{name: "session_chunked", session: true, chunked: true, status: http.StatusOK, reads: true},
		{name: "unauthorized", forbidden: true, status: http.StatusUnauthorized, code: "M_UNKNOWN_TOKEN"},
		{name: "different_upload_purpose", wrongPurpose: true, status: http.StatusForbidden, code: "M_FORBIDDEN"},
		{name: "unequal_staged_actor_pair", unequalPair: true, status: http.StatusForbidden, code: "M_FORBIDDEN"},
		{name: "declared_oversize", maxSize: 3, status: http.StatusRequestEntityTooLarge, code: "M_TOO_LARGE"},
		{name: "chunked_oversize", maxSize: 3, chunked: true, reads: true, status: http.StatusRequestEntityTooLarge, code: "M_TOO_LARGE"},
		{name: "invalid_filename", query: "filename=%FF", status: http.StatusBadRequest, code: "M_INVALID_PARAM"},
		{name: "file_type_refused", mime: "image/png", status: http.StatusForbidden, code: "M_FORBIDDEN"},
		{name: "stalled_upload", stalled: true, reads: true, status: http.StatusRequestTimeout, code: "M_UNKNOWN"},
		{name: "publication_refusal", publishDenied: true, reads: true, status: http.StatusForbidden, code: "M_FORBIDDEN"},
		{name: "completion_refusal", finishRefusal: true, reads: true, status: http.StatusForbidden, code: "M_FORBIDDEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upload := newMatrixRawUploadTest(t, tc)
			request := upload.request(t, tc, pdf)
			response := httptest.NewRecorder()
			upload.router.ServeHTTP(response, request)
			require.Equal(t, tc.status, response.Code, response.Body.String())
			require.Equal(t, tc.reads, request.Body.(*matrixUploadBody).read)
			if tc.status == http.StatusOK {
				require.JSONEq(t, `{"content_uri":"`+upload.uri+`"}`, response.Body.String())
				require.Empty(t, response.Header().Values("Set-Cookie"))
			} else {
				require.Contains(t, response.Body.String(), tc.code)
				require.NotContains(t, response.Body.String(), "content_uri")
			}
			require.Equal(t, tc.status == http.StatusOK || tc.finishRefusal || tc.publishDenied, upload.publication != nil)
			if upload.publication != nil {
				require.Equal(t, "report 1.pdf", upload.publication.Upload.Name)
				require.Equal(t, int64(len(pdf)), upload.publication.Blob.Size)
				require.Equal(t, "application/pdf", upload.publication.MIME)
				require.Equal(t, upload.claims.Effective, upload.publication.Upload.Effective)
				require.Equal(t, upload.claims.FileID, upload.publication.Upload.FileID)
				require.Equal(t, app.MatrixUploadPurpose, upload.publication.Upload.Purpose)
			}
		})
	}
}

type matrixRawUploadTest struct {
	router           http.Handler
	claims           app.UploadClaims
	publication      *app.FilePublication
	fileID           uuid.UUID
	uri              string
	session, chunked bool
}

func newMatrixRawUploadTest(t *testing.T, tc matrixRawUploadCase) *matrixRawUploadTest {
	t.Helper()
	signer, verifier := matrixMediaCodecs(t)
	actor := uuid.New()
	if tc.maxSize == 0 {
		tc.maxSize = 256
	}
	fixture := &matrixRawUploadTest{
		claims: app.UploadClaims{FileID: uuid.New(), Bucket: actor, Owner: actor, Requester: actor, Effective: actor, Attributed: actor,
			Action: app.UploadStageMedia, Purpose: app.MatrixUploadPurpose,
			MaxSize: tc.maxSize, AllowedMIME: []string{"application/pdf", "application/octet-stream"}},
		fileID: uuid.New(), uri: "mxc://platform.test/" + uuid.NewString(), session: tc.session, chunked: tc.chunked,
	}
	if tc.wrongPurpose {
		fixture.claims.Purpose = ""
		fixture.claims.Action = app.UploadCreateAndAttach
		fixture.claims.Destination = &app.UploadDestination{Slot: "attachment"}
	}
	if tc.unequalPair {
		fixture.claims.Requester = uuid.New()
	}
	token, err := signer.SignUpload(t.Context(), fixture.claims, time.Now())
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/matrix/media/admit":
			fixture.admit(t, w, r, token, tc.forbidden)
		case "/internal/matrix/media/complete":
			fixture.complete(t, w, r, token, tc.finishRefusal)
		default:
			t.Errorf("unexpected core path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	startCoreH2C(t, server)
	t.Cleanup(server.Close)
	core, err := NewFileCoreClient(server.URL, time.Second)
	require.NoError(t, err)
	t.Cleanup(core.Close)
	verdicts, err := fileverdict.NewCoreVerdictClient(core)
	require.NoError(t, err)
	staging, err := storage.NewLocal(t.Context(), t.TempDir())
	require.NoError(t, err)
	publisher := matrixUploadPublisher(func(publication app.FilePublication) (app.UploadedFile, error) {
		fixture.publication = &publication
		if tc.publishDenied {
			return app.UploadedFile{}, domain.ErrForbidden
		}
		return app.UploadedFile{ID: fixture.fileID}, nil
	})
	router := chi.NewRouter()
	require.NoError(t, MatrixMediaRoutes(router, MatrixMediaDeps{
		Ingest: &app.FileIngestService{Staging: staging, Publisher: publisher}, UploadVerifier: verifier, UploadBody: keepMatrixUploadBody,
		Download: &app.FileDownloadService{Verdicts: verdicts}, Core: core, Boundary: matrixclient.BearerBoundary(), Logger: zap.NewNop(),
	}))
	fixture.router = router
	return fixture
}

func (f *matrixRawUploadTest) request(t *testing.T, tc matrixRawUploadCase, body string) *http.Request {
	t.Helper()
	path := "/_matrix/media/v3/upload"
	if tc.query == "" {
		tc.query = "filename=report+1.pdf"
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path+"?"+tc.query, strings.NewReader(body))
	request.Body = &matrixUploadBody{ReadCloser: request.Body, stalled: tc.stalled}
	if !f.chunked && tc.mime == "" {
		tc.mime = "application/pdf"
	}
	if f.chunked {
		request.ContentLength = -1
	}
	request.Header.Set("Content-Type", tc.mime)
	request.Header.Set("X-Alkemio-Request-Context", "gateway-actor")
	if f.session {
		request.Header.Set("X-Alkemio-Client", "web")
		request.Header.Set("X-Alkemio-Client-Instance", f.claims.FileID.String())
		request.Header.Set("Cookie", "matrix=session")
	} else {
		request.Header.Set("Authorization", "Bearer element-token")
	}
	return request
}

func (f *matrixRawUploadTest) admit(t *testing.T, w http.ResponseWriter, r *http.Request, token string, forbidden bool) {
	t.Helper()
	assert.Equal(t, "gateway-actor", r.Header.Get("X-Alkemio-Request-Context"))
	var input struct {
		MIME string `json:"mime"`
		Size int64  `json:"size"`
	}
	assert.NoError(t, json.NewDecoder(r.Body).Decode(&input))
	assert.Empty(t, r.Header.Get("Cookie"))
	assert.Empty(t, r.Header.Get("Authorization"))
	assert.Empty(t, r.Header.Get("X-Alkemio-Client-Instance"))
	if f.chunked {
		assert.Zero(t, input.Size)
		assert.Equal(t, "application/octet-stream", input.MIME)
	} else {
		assert.Positive(t, input.Size)
	}
	if forbidden {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"errcode": "M_UNKNOWN_TOKEN"})
		return
	}
	w.Header().Add("Set-Cookie", "admission=renewed")
	writeJSON(w, http.StatusOK, app.MatrixUploadAdmission{Intent: token})
}

func (f *matrixRawUploadTest) complete(t *testing.T, w http.ResponseWriter, r *http.Request, token string, refused bool) {
	t.Helper()
	var input struct {
		Intent string    `json:"intent"`
		File   uuid.UUID `json:"file_id"`
	}
	assert.NoError(t, json.NewDecoder(r.Body).Decode(&input))
	assert.Equal(t, token, input.Intent)
	assert.Equal(t, f.fileID, input.File)
	if refused {
		writeJSON(w, http.StatusForbidden, map[string]string{"errcode": "M_FORBIDDEN"})
		return
	}
	w.Header().Add("Set-Cookie", "completion=renewed")
	writeJSON(w, http.StatusOK, app.MatrixUploadCompletion{ContentURI: f.uri})
}

type matrixUploadBody struct {
	io.ReadCloser
	read, stalled bool
}

func (b *matrixUploadBody) Read(p []byte) (int, error) {
	b.read = true
	if b.stalled {
		return 0, app.ErrUploadStalled
	}
	return b.ReadCloser.Read(p)
}

type matrixUploadPublisher func(app.FilePublication) (app.UploadedFile, error)

func (f matrixUploadPublisher) ReplayUpload(context.Context, app.FileUpload) (app.UploadedFile, error) {
	return app.UploadedFile{}, nil
}

func (f matrixUploadPublisher) PublishFile(_ context.Context, upload app.FilePublication, _ func(context.Context, string, string) error) (app.UploadedFile, error) {
	return f(upload)
}

func matrixMediaCodecs(t *testing.T) (*UploadTokenCodec, *UploadTokenCodec) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := NewUploadTokenSigner("uploads", private)
	require.NoError(t, err)
	verifier, err := NewUploadTokenVerifier(map[string]ed25519.PublicKey{"uploads": public})
	require.NoError(t, err)
	return signer, verifier
}

func keepMatrixUploadBody(_ http.ResponseWriter, body io.ReadCloser, _ int64) io.ReadCloser {
	return body
}
