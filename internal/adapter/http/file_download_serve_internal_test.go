package http

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/app"
)

// The deadline and logging tests are file-service's response_test.go and middleware_test.go (e1f7f37) over the lifted shell.

type deadlineResponseWriter struct {
	header               http.Header
	deadlines            []time.Time
	flushes              int
	deadlineCallsAtFlush int
}

func (w *deadlineResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *deadlineResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *deadlineResponseWriter) WriteHeader(int)             {}

func (w *deadlineResponseWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadlines = append(w.deadlines, deadline)
	return nil
}

func (w *deadlineResponseWriter) FlushError() error {
	w.flushes++
	w.deadlineCallsAtFlush = len(w.deadlines)
	return nil
}

func TestWriteIdleGuardRollsTheDeadlineAndClearsIt(t *testing.T) {
	w := &deadlineResponseWriter{}
	g := newWriteIdleGuard(w, time.Second)
	g.refresh()
	g.refresh()
	g.close()
	require.Len(t, w.deadlines, 4, "one arm, one refresh per write, then the clear")
	for _, deadline := range w.deadlines[:3] {
		require.False(t, deadline.IsZero())
	}
	require.True(t, w.deadlines[3].IsZero())

	transport := &deadlineResponseWriter{}
	through := newWriteIdleGuard(&statusWriter{ResponseWriter: transport}, time.Second)
	through.close()
	require.Len(t, transport.deadlines, 2, "the guard reaches the transport through the logging wrapper")
}

func TestResponseWriteDeadlineArmsLazilyRollsFlushesAndClears(t *testing.T) {
	w := &deadlineResponseWriter{}
	handler := ResponseWriteDeadline(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Empty(t, w.deadlines, "no deadline while the request body is read")
		rw.WriteHeader(http.StatusOK)
		_, _ = rw.Write([]byte("body"))
	}))
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("request body")))
	require.Len(t, w.deadlines, 4, "header, body, the final flush's refresh, then the clear")
	require.Equal(t, []int{1, 3}, []int{w.flushes, w.deadlineCallsAtFlush})
	require.True(t, w.deadlines[3].IsZero())

	implicit := &deadlineResponseWriter{}
	ResponseWriteDeadline(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).
		ServeHTTP(implicit, httptest.NewRequest(http.MethodGet, "/", nil))
	require.Len(t, implicit.deadlines, 2, "the implicit final response is bounded too")
	require.Equal(t, 1, implicit.flushes)

	panicking := &deadlineResponseWriter{}
	require.Panics(t, func() {
		ResponseWriteDeadline(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })).
			ServeHTTP(panicking, httptest.NewRequest(http.MethodGet, "/", nil))
	})
	require.Zero(t, panicking.flushes, "a panic reaches the recoverer before anything commits")
	require.Empty(t, panicking.deadlines)
}

type faultyBlob struct {
	*bytes.Reader
	after int
	read  int
}

func (f *faultyBlob) Read(p []byte) (int, error) {
	if f.read >= f.after {
		return 0, errors.New("nfs stale handle")
	}
	n, err := f.Reader.Read(p[:min(len(p), f.after-f.read)])
	f.read += n
	return n, err
}

func (*faultyBlob) Close() error { return nil }

type goneClient struct{ *httptest.ResponseRecorder }

func (goneClient) Write([]byte) (int, error) { return 0, errors.New("client went away") }

// TestServeFileAbortsOnABackendReadFault: a read fault after the status line went out is logged and aborts the connection,
// so a truncated body never passes for a clean end; a client that went away is not logged.
func TestServeFileAbortsOnABackendReadFault(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	file := app.FileDownload{BlobName: "blob", MIME: "video/mp4", Size: 64}
	request := httptest.NewRequestWithContext(app.WithRequestLogger(t.Context(), zap.New(core)), http.MethodGet, "/api/files/x", nil)
	require.PanicsWithValue(t, http.ErrAbortHandler, func() {
		serveDownloadedFile(httptest.NewRecorder(), request, file, &faultyBlob{Reader: bytes.NewReader(make([]byte, 64)), after: 16})
	})
	require.Equal(t, 1, logs.FilterMessage("blob stream truncated by a backend read fault, aborting the connection").Len())

	require.NotPanics(t, func() {
		serveDownloadedFile(goneClient{httptest.NewRecorder()}, request, file, &faultyBlob{Reader: bytes.NewReader(make([]byte, 64)), after: 64})
	})
	require.Equal(t, 1, logs.Len(), "a client that went away is not a backend fault")
}
