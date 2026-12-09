package http

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestMatrixMediaThumbnailRequiresReadAndReturnsPrivateOutput(t *testing.T) {
	for _, tc := range []struct {
		name, variant, query, code string
		status                     int
		denied, noImage, noEngine  bool
		renderError                error
		blobReads, renders         int
	}{
		{name: "crop", query: "width=24&height=18&method=crop", status: 200, blobReads: 1, renders: 1},
		{name: "no_room_read", status: 404, code: "M_NOT_FOUND", denied: true},
		{name: "non_image", status: 404, code: "M_NOT_FOUND", noImage: true},
		{name: "zero_width", query: "width=0&height=18", status: 400, code: "M_INVALID_PARAM", blobReads: 1},
		{name: "unsupported_method", query: "width=24&height=18&method=stretch", status: 400, code: "M_INVALID_PARAM", blobReads: 1},
		{name: "no_engine", query: "width=24&height=18", status: 501, code: "M_UNRECOGNIZED", noEngine: true, blobReads: 1},
		{name: "pixel_limit", query: "width=24&height=18", status: 413, code: "M_TOO_LARGE", renderError: app.ErrImagePixelBudget, blobReads: 1, renders: 1},
		{name: "decode_failed", query: "width=24&height=18", status: 500, code: "M_UNKNOWN", renderError: errors.New("private image decoder error"), blobReads: 1, renders: 1},
		{name: "invalid_download_name", variant: "download", status: 404, code: "M_NOT_FOUND", blobReads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const source = "image from storage"
			const thumbnail = "rendered png"
			file, locator := uuid.New(), uuid.New()
			verdict := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Add("Set-Cookie", "matrix=renewed")
				writeJSON(w, http.StatusOK, fileverdict.MatrixRead{FileID: file, CanRead: !tc.denied})
			}))
			startCoreH2C(t, verdict)
			t.Cleanup(verdict.Close)
			core, err := NewFileCoreClient(verdict.URL, time.Second)
			require.NoError(t, err)
			t.Cleanup(core.Close)
			verdicts, err := fileverdict.NewCoreVerdictClient(core)
			require.NoError(t, err)
			_, verifier := matrixMediaCodecs(t)
			mime := "image/png"
			if tc.noImage {
				mime = "application/pdf"
			}
			reader := &matrixTestMediaReader{Reader: bytes.NewReader([]byte(source))}
			var reads, renders int
			d := MatrixMediaDeps{
				Core: core, Ingest: &app.FileIngestService{}, UploadVerifier: verifier, UploadBody: keepMatrixUploadBody,
				Download: &app.FileDownloadService{Verdicts: verdicts,
					Repository: matrixTestMediaRepo{mime: mime},
					Cache: matrixTestBlobCache(func() app.BlobReader {
						reads++
						return reader
					})},
				Boundary: matrixclient.BearerBoundary(),
				Logger:   zap.NewNop(),
			}
			if !tc.noEngine {
				d.Thumbnails = matrixTestThumbnail(func(src io.Reader, dst io.Writer, width, height int, crop bool) error {
					renders++
					require.Equal(t, 24, width)
					require.Equal(t, 18, height)
					require.Equal(t, tc.name == "crop", crop)
					body, err := io.ReadAll(src)
					require.NoError(t, err)
					require.Equal(t, source, string(body))
					_, err = io.WriteString(dst, thumbnail)
					require.NoError(t, err)
					return tc.renderError
				})
			}
			router := chi.NewRouter()
			require.NoError(t, MatrixMediaRoutes(router, d))
			path := "/_matrix/client/v1/media/thumbnail/matrix.test/" + locator.String() + "?" + tc.query
			if tc.variant == "download" {
				path = "/_matrix/client/v1/media/download/matrix.test/" + locator.String() + "/%25"
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)
			require.Equal(t, tc.status, resp.Code, resp.Body.String())
			require.Empty(t, resp.Header().Values("Set-Cookie"))
			require.Equal(t, tc.blobReads, reads)
			require.Equal(t, tc.renders, renders)
			require.Equal(t, reads > 0, reader.closed)
			if tc.status == http.StatusOK {
				require.Equal(t, thumbnail, resp.Body.String())
				require.Equal(t, "image/png", resp.Header().Get("Content-Type"))
				require.Equal(t, "private, no-store", resp.Header().Get("Cache-Control"))
			} else {
				require.Contains(t, resp.Body.String(), tc.code)
				require.NotContains(t, resp.Body.String(), thumbnail)
				require.NotContains(t, resp.Body.String(), "private image decoder error")
			}
		})
	}
}

type matrixTestMediaRepo struct {
	app.FileDownloadRepository
	mime string
}

func (r matrixTestMediaRepo) DownloadFile(context.Context, uuid.UUID, app.FileAccessRequest, *[32]byte) (app.FileDownload, error) {
	return app.FileDownload{MIME: r.mime}, nil
}

type matrixTestBlobCache func() app.BlobReader

func (f matrixTestBlobCache) Open(context.Context, app.Blob, []app.BlobStorage) (app.BlobReader, error) {
	return f(), nil
}

type matrixTestMediaReader struct {
	*bytes.Reader
	closed bool
}

func (r *matrixTestMediaReader) Close() error {
	r.closed = true
	return nil
}

type matrixTestThumbnail func(io.Reader, io.Writer, int, int, bool) error

func (f matrixTestThumbnail) Thumbnail(_ context.Context, src io.Reader, dst io.Writer, width, height int, crop bool) error {
	return f(src, dst, width, height, crop)
}
