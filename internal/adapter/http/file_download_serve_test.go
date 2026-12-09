package http_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/domain"
)

// The serving tests below are file-service's (serve_security_test.go, serve_range_test.go, public_handler_test.go at e1f7f37)
// over the lifted shell and the canonical adapters: a granted verdict, the download row and the byte cache.

type describedFile struct {
	file       app.FileDownload
	references map[string][]app.MediaReference
}

func (d describedFile) DownloadFile(context.Context, uuid.UUID, app.FileAccessRequest, *[32]byte) (app.FileDownload, error) {
	return d.file, nil
}

func (d describedFile) MediaReference(_ context.Context, ref string) ([]app.MediaReference, error) {
	return d.references[ref], nil
}

type bytesReader struct{ *bytes.Reader }

func (bytesReader) Close() error { return nil }

type countingCache struct {
	data  []byte
	opens atomic.Int32
}

func (c *countingCache) Open(context.Context, app.Blob, []app.BlobStorage) (app.BlobReader, error) {
	c.opens.Add(1)
	return bytesReader{bytes.NewReader(c.data)}, nil
}

type serveFixture struct {
	router  chi.Router
	cache   *countingCache
	etag    string
	payload []byte
}

func newServeFixture(t *testing.T, mime, name string, payload []byte, verdict error) serveFixture {
	t.Helper()
	verdicts, err := fileverdict.NewCoreVerdictClient(fixedVerdict{err: verdict})
	require.NoError(t, err)
	hash := sha256.Sum256(payload)
	cache := &countingCache{data: payload}
	router := chi.NewRouter()
	httpadapter.FileDownloadRoutes(router, &app.FileDownloadService{Verdicts: verdicts, Cache: cache,
		Repository: describedFile{file: app.FileDownload{BlobName: "blob", Hash: hash, Size: int64(len(payload)), MIME: mime, Name: name}}},
		zap.NewNop())
	return serveFixture{router: router, cache: cache, etag: `"` + hex.EncodeToString(hash[:]) + `"`, payload: payload}
}

func (f serveFixture) serve(t *testing.T, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/files/"+uuid.NewString(), nil)
	request.Header.Set(middleware.ForwardedActorIDHeader, uuid.Nil.String())
	for key, value := range header {
		request.Header.Set(key, value)
	}
	response := httptest.NewRecorder()
	f.router.ServeHTTP(response, request)
	return response
}

// TestServedFileHeadersHardenActiveContent: every response carries nosniff, Cache-Control private and the content-hash ETag;
// the active-content types, matched on the normalized MIME, download, and inert media stays inline.
func TestServedFileHeadersHardenActiveContent(t *testing.T) {
	for mime, disposition := range map[string]string{
		"text/html": "attachment", "application/xhtml+xml": "attachment", "image/svg+xml": "attachment",
		"application/xml": "attachment", "application/xslt+xml": "attachment", "text/xsl": "attachment",
		"message/rfc822": "attachment", "multipart/related": "attachment", "application/x-mimearchive": "attachment",
		"text/html; charset=utf-8": "attachment", "TEXT/HTML": "attachment", "Image/SVG+XML; charset=UTF-8": "attachment",
		"  text/html  ": "attachment", "image/png": "inline", "application/pdf": "inline", "text/plain": "inline",
		"text/plain; charset=utf-8": "inline", "application/octet-stream": "inline",
	} {
		f := newServeFixture(t, mime, "", []byte("payload"), nil)
		response := f.serve(t, nil)
		require.Equal(t, http.StatusOK, response.Code, mime)
		require.Equal(t, "nosniff", response.Header().Get("X-Content-Type-Options"), mime)
		require.Equal(t, disposition, response.Header().Get("Content-Disposition"), mime)
		require.Equal(t, "private, no-cache", response.Header().Get("Cache-Control"), mime)
		require.Equal(t, f.etag, response.Header().Get("ETag"), mime)
	}
}

// TestEveryXMLFamilyTypeDownloads: every `+xml` type the detector can store, the family roots and declared dialects in any
// spelling download; types that merely mention xml stay inline.
func TestEveryXMLFamilyTypeDownloads(t *testing.T) {
	for _, mime := range []string{
		"application/atom+xml", "application/gml+xml", "application/gpx+xml", "application/owl+xml", "application/rss+xml",
		"application/vnd.garmin.tcx+xml", "application/vnd.google-earth.kml+xml",
		"application/vnd.ms-package.3dmanufacturing-3dmodel+xml", "application/vnd.ms-visio.drawing.main+xml",
		"application/xhtml+xml", "application/x-xliff+xml", "image/svg+xml", "model/vnd.collada+xml", "model/x3d+xml",
		"application/xml", "text/xml", "application/rdf+xml", "application/mathml+xml", "application/xslt+xml",
		"application/vnd.mozilla.xul+xml", "application/dash+xml", "Application/GPX+XML", "application/gpx+xml; charset=utf-8",
		"  model/x3d+xml  ",
	} {
		response := newServeFixture(t, mime, "payload", []byte("payload"), nil).serve(t, nil)
		require.True(t, strings.HasPrefix(response.Header().Get("Content-Disposition"), "attachment"), mime)
	}
	for _, mime := range []string{
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", "application/xml-dtd",
		"text/xml-external-parsed-entity", "image/png", "application/pdf",
	} {
		require.Equal(t, "inline", newServeFixture(t, mime, "", []byte("payload"), nil).serve(t, nil).Header().Get("Content-Disposition"), mime)
	}
}

// TestServedFileNamesAreSanitizedHeaderValues: the occurrence's name is sanitized into the ASCII fallback and RFC 8187-encoded
// into filename*, for a forced download and for an inline file alike, and no name can inject header content.
func TestServedFileNamesAreSanitizedHeaderValues(t *testing.T) {
	for _, tc := range []struct{ mime, name, want string }{
		{"text/html", "report.html", `attachment; filename="report.html"; filename*=UTF-8''report.html`},
		{"text/html", "жар птица.html", `attachment; filename="______ __________.html"; ` +
			`filename*=UTF-8''%D0%B6%D0%B0%D1%80%20%D0%BF%D1%82%D0%B8%D1%86%D0%B0.html`},
		{"text/html", "a\";x=1\r\nSet-Cookie: p=1;.html",
			`attachment; filename="a__x=1__Set-Cookie: p=1_.html"; filename*=UTF-8''a%22%3Bx%3D1%0D%0ASet-Cookie%3A%20p%3D1%3B.html`},
		{"text/html", "   ", "attachment"},
		{"application/pdf", `a/";b.pdf`, `inline; filename="a___b.pdf"; filename*=UTF-8''a%2F%22%3Bb.pdf`},
	} {
		disposition := newServeFixture(t, tc.mime, tc.name, []byte("payload"), nil).serve(t, nil).Header().Get("Content-Disposition")
		require.Equal(t, tc.want, disposition, tc.name)
		require.NotContains(t, disposition, "\r")
		require.NotContains(t, disposition, "\n")
	}
}

// TestRevalidationIsAnsweredBeforeAnyByteIsOpened: a request naming the current ETag gets 304 with the same hardening, since a
// cache refreshes its stored headers from it, and no byte is fetched; any other validator gets the bytes.
func TestRevalidationIsAnsweredBeforeAnyByteIsOpened(t *testing.T) {
	for mime, disposition := range map[string]string{
		"text/html": `attachment; filename="page.html"; filename*=UTF-8''page.html`,
		"image/png": `inline; filename="page.html"; filename*=UTF-8''page.html`,
	} {
		f := newServeFixture(t, mime, "page.html", []byte("payload"), nil)
		response := f.serve(t, map[string]string{"If-None-Match": f.etag})
		require.Equal(t, http.StatusNotModified, response.Code, mime)
		require.Equal(t, "nosniff", response.Header().Get("X-Content-Type-Options"))
		require.Equal(t, disposition, response.Header().Get("Content-Disposition"))
		require.Equal(t, f.etag, response.Header().Get("ETag"))
		require.Zero(t, f.cache.opens.Load(), "a revalidation opens no byte")
		require.Equal(t, http.StatusOK, f.serve(t, map[string]string{"If-None-Match": `"stale"`}).Code)
		require.Equal(t, int32(1), f.cache.opens.Load())
	}
}

func rangePayload() []byte {
	payload := make([]byte, 1000)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	return payload
}

// TestRangesAnswerPartialContent: byte ranges answer 206 with the exact slice and Content-Range; no range serves the whole
// blob; an unsatisfiable range is 416 with no blob byte; If-Range resumes only while the blob is unchanged.
func TestRangesAnswerPartialContent(t *testing.T) {
	for header, want := range map[string]struct {
		start, end   int
		contentRange string
	}{
		"bytes=0-1": {0, 1, "bytes 0-1/1000"}, "bytes=100-199": {100, 199, "bytes 100-199/1000"},
		"bytes=990-": {990, 999, "bytes 990-999/1000"}, "bytes=-10": {990, 999, "bytes 990-999/1000"},
	} {
		f := newServeFixture(t, "video/mp4", "", rangePayload(), nil)
		response := f.serve(t, map[string]string{"Range": header})
		require.Equal(t, http.StatusPartialContent, response.Code, header)
		require.Equal(t, want.contentRange, response.Header().Get("Content-Range"), header)
		require.Equal(t, strconv.Itoa(want.end-want.start+1), response.Header().Get("Content-Length"), header)
		require.Equal(t, f.payload[want.start:want.end+1], response.Body.Bytes(), header)
		require.Equal(t, f.etag, response.Header().Get("ETag"))
		require.Equal(t, "nosniff", response.Header().Get("X-Content-Type-Options"))
	}
	f := newServeFixture(t, "video/mp4", "", rangePayload(), nil)
	whole := f.serve(t, nil)
	require.Equal(t, http.StatusOK, whole.Code)
	require.Equal(t, "1000", whole.Header().Get("Content-Length"))
	require.Equal(t, f.payload, whole.Body.Bytes())
	unsatisfiable := f.serve(t, map[string]string{"Range": "bytes=1000-"})
	require.Equal(t, http.StatusRequestedRangeNotSatisfiable, unsatisfiable.Code)
	require.Equal(t, "bytes */1000", unsatisfiable.Header().Get("Content-Range"))
	require.NotContains(t, unsatisfiable.Body.String(), string(f.payload[:16]))
	require.Equal(t, http.StatusPartialContent, f.serve(t, map[string]string{"Range": "bytes=0-1", "If-Range": f.etag}).Code)
	stale := f.serve(t, map[string]string{"Range": "bytes=0-1", "If-Range": `"stale"`})
	require.Equal(t, http.StatusOK, stale.Code)
	require.Equal(t, f.payload, stale.Body.Bytes(), "a stale validator gets the whole current blob, never a slice")
}

// TestDeniedRangeNeverOpensBytes: a refused verdict answers before any byte is opened.
func TestDeniedRangeNeverOpensBytes(t *testing.T) {
	f := newServeFixture(t, "video/mp4", "", rangePayload(), domain.ErrForbidden)
	require.Equal(t, http.StatusForbidden, f.serve(t, map[string]string{"Range": "bytes=0-1"}).Code)
	require.Zero(t, f.cache.opens.Load())
}

type capturingVerdict struct {
	fileverdict.Transport
	asked []fileverdict.FileRequest
}

func (v *capturingVerdict) CheckFile(_ context.Context, request fileverdict.FileRequest) error {
	v.asked = append(v.asked, request)
	return nil
}

// TestByReferenceServesThroughTheRoomsOccurrence is the kept legacy route: the media id names the
// room's mxc locator and the bytes are read through that message occurrence, for GET and the readiness HEAD; the legacy query
// shape is enforced, an unknown media id is absent and two locators for one media id are the named ambiguity.
func TestByReferenceServesThroughTheRoomsOccurrence(t *testing.T) {
	room, file, other := uuid.New(), uuid.New(), uuid.New()
	verdict := &capturingVerdict{}
	verdicts, err := fileverdict.NewCoreVerdictClient(verdict)
	require.NoError(t, err)
	payload := []byte("chat attachment")
	hash := sha256.Sum256(payload)
	router := chi.NewRouter()
	httpadapter.FileDownloadRoutes(router, &app.FileDownloadService{Verdicts: verdicts, Cache: &countingCache{data: payload},
		Repository: describedFile{file: app.FileDownload{BlobName: "blob", Hash: hash, Size: int64(len(payload)), MIME: "image/png"},
			references: map[string][]app.MediaReference{"media_Id-1": {{Room: room, File: file}},
				"twice": {{Room: room, File: file}, {Room: other, File: file}}}}}, zap.NewNop())
	call := func(method, query string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		request := httptest.NewRequestWithContext(t.Context(), method, "/api/private/rest/storage/file/by-reference?"+query, nil)
		request.Header.Set(middleware.ForwardedActorIDHeader, uuid.Nil.String())
		router.ServeHTTP(response, request)
		return response
	}
	bucket := uuid.NewString()
	got := call(http.MethodGet, "bucketId="+bucket+"&ref=media_Id-1")
	require.Equal(t, http.StatusOK, got.Code)
	require.Equal(t, payload, got.Body.Bytes())
	require.Len(t, verdict.asked, 1)
	require.Equal(t, file, verdict.asked[0].FileID)
	require.Equal(t, room, *verdict.asked[0].Owner)
	require.Equal(t, "media", *verdict.asked[0].Slot, "READ on the file through the room's message occurrence")
	head := call(http.MethodHead, "bucketId="+bucket+"&ref=media_Id-1")
	require.Equal(t, http.StatusOK, head.Code)
	require.Empty(t, head.Body.Bytes())

	for _, query := range []string{"ref=media_Id-1", "bucketId=not-a-uuid&ref=media_Id-1", "bucketId=" + uuid.Nil.String() + "&ref=media_Id-1",
		"bucketId=" + bucket + "&bucketId=" + bucket + "&ref=media_Id-1", "bucketId=" + bucket, "bucketId=" + bucket + "&ref=a&ref=b",
		"bucketId=" + bucket + "&ref=..%2Fescape", "bucketId=" + bucket + "&ref="} {
		require.Equal(t, http.StatusBadRequest, call(http.MethodGet, query).Code, query)
	}
	require.Equal(t, http.StatusNotFound, call(http.MethodGet, "bucketId="+bucket+"&ref=unknown").Code)
	ambiguous := call(http.MethodGet, "bucketId="+bucket+"&ref=twice")
	require.Equal(t, http.StatusBadRequest, ambiguous.Code)
	require.Contains(t, ambiguous.Body.String(), "ambiguous_file_occurrence")
	require.Len(t, verdict.asked, 2, "only resolved references ask core")
}
