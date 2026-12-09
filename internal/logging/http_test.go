package logging_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/logging"
)

func TestRegisteredHealthProbesSkipCompletionsAndKeepFailures(t *testing.T) {
	var output bytes.Buffer
	logger := logging.New(&output, "file", logging.Settings{Level: zap.ErrorLevel, AccessLog: true})
	router := chi.NewRouter()
	router.Use(logging.HTTP(logger, false))
	for _, path := range []string{"/live", "/healthz", "/files"} {
		router.Get(path, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	}
	router.Get("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	for _, path := range []string{"/live", "/health", "/healthz", "/files"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if path == "/health" {
			id := w.Header().Get(logging.ErrorHeader)
			require.NoError(t, uuid.Validate(id))
			require.Contains(t, output.String(), `"errorId":"`+id+`"`)
		}
	}
	require.Equal(t, 1, strings.Count(output.String(), `"event":"request completed"`))
	require.Contains(t, output.String(), `"message":"GET /files → 204 in `)
	require.Contains(t, output.String(), `"message":"GET /health → 503 Service Unavailable"`)
	require.Contains(t, output.String(), `"action":"/files"`)
}

func TestHTTPPreservesLegacyEchoAndSeparatesPrivateCorrelation(t *testing.T) {
	const callerValue = "credential-shaped-caller-id"
	want := uuid.NewSHA1(uuid.NameSpaceURL, []byte("alkemio:request-id:"+callerValue))
	spoof := uuid.New()
	core, logs := observer.New(zap.InfoLevel)
	var seen *uuid.UUID
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = logging.CorrelationID(r.Context())
		out := httptest.NewRequest(http.MethodGet, "/internal", nil).WithContext(r.Context())
		logging.ForwardCorrelation(out)
		require.Equal(t, seen.String(), out.Header.Get(logging.CorrelationHeader))
		w.WriteHeader(http.StatusNoContent)
	})
	router := chi.NewRouter()
	router.Get("/files/{id}", handler.ServeHTTP)
	for _, trusted := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, "/files/private-filename?token=private-query", nil)
		req.Header.Set(logging.RequestHeader, callerValue)
		req.Header.Set(logging.CorrelationHeader, spoof.String())
		w := httptest.NewRecorder()
		logging.HTTP(zap.New(core), trusted)(router).ServeHTTP(w, req)
		require.Equal(t, callerValue, w.Header().Get(logging.RequestHeader))
		if trusted {
			require.Equal(t, &spoof, seen)
		} else {
			require.Equal(t, &want, seen)
		}
	}
	entries := logs.FilterMessage("request completed").All()
	require.Len(t, entries, 2)
	require.NotEqual(t, entries[0].ContextMap()["requestId"], entries[1].ContextMap()["requestId"])
	for _, entry := range entries {
		require.Equal(t, "/files/{id}", entry.ContextMap()["action"])
		require.EqualValues(t, 204, entry.ContextMap()["status"])
		require.NotContains(t, entry.ContextMap(), "path")
		require.NotContains(t, entry.ContextMap(), "clientIP")
	}
	for _, values := range [][]string{{"invalid:opaque"}, {"same", "same"}} {
		req := httptest.NewRequest(http.MethodGet, "/files/unknown", nil)
		req.Header[http.CanonicalHeaderKey(logging.RequestHeader)] = values
		w := httptest.NewRecorder()
		logging.HTTP(zap.New(core), false)(router).ServeHTTP(w, req)
		require.NoError(t, uuid.Validate(w.Header().Get(logging.RequestHeader)))
	}
}

func TestCorrelationRequiresOneCanonicalNonzeroUUID(t *testing.T) {
	id := uuid.New()
	require.Equal(t, &id, logging.ParseCorrelation([]string{id.String()}))
	for _, input := range [][]string{nil, {"opaque"}, {uuid.Nil.String()}, {id.String(), id.String()}, {"{" + id.String() + "}"}} {
		require.Nil(t, logging.ParseCorrelation(input))
	}
}

func TestResponseRequestIDJoinsFailureAndCompletion(t *testing.T) {
	const legacyID = "legacy-browser-id"
	for _, callerID := range []string{"", uuid.NewString(), legacyID} {
		var output bytes.Buffer
		router := chi.NewRouter()
		router.Use(logging.HTTP(logging.New(&output, "core", logging.Settings{}), false))
		router.Get("/refused", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		})
		req := httptest.NewRequest(http.MethodGet, "/refused", nil)
		if callerID != "" {
			req.Header.Set(logging.RequestHeader, callerID)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		id := w.Header().Get(logging.RequestHeader)
		require.Equal(t, http.StatusForbidden, w.Code)
		if callerID != "" {
			require.Equal(t, callerID, id)
		}
		if callerID == legacyID {
			require.NotContains(t, output.String(), legacyID)
			require.NotContains(t, output.String(), `"httpRequestId"`)
		} else {
			require.NoError(t, uuid.Validate(id))
			require.Equal(t, 2, strings.Count(output.String(), `"httpRequestId":"`+id+`"`))
		}
		require.Contains(t, output.String(), `"event":"request failed"`)
		require.Contains(t, output.String(), `"event":"request completed"`)
	}
}

func TestNestedRouterUsesItsRegisteredRouteAndLogsOnce(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	instrument := logging.HTTP(zap.New(core), false)
	inner := chi.NewRouter()
	inner.Use(instrument)
	inner.Get("/wopi/files/{fileID}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	outer := chi.NewRouter()
	outer.Use(instrument)
	outer.HandleFunc("/wopi/*", func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, nil)))
	})
	outer.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/wopi/files/private-path-value", nil))
	entries := logs.FilterMessage("request completed").All()
	require.Len(t, entries, 1)
	require.Equal(t, "/wopi/files/{fileID}", entries[0].ContextMap()["action"])
	require.Equal(t, "/wopi/files/{fileID}", entries[0].ContextMap()["route"])
	failures := logs.FilterMessage("request failed").All()
	require.Len(t, failures, 1)
	require.Equal(t, "/wopi/files/{fileID}", failures[0].ContextMap()["route"])
}

func TestHTTPErrorPanicAndStreamCommit(t *testing.T) {
	var output bytes.Buffer
	var expectedID uuid.UUID
	router := chi.NewRouter()
	router.Use(logging.HTTP(logging.New(&output, "core", logging.Settings{}), false))
	router.Get("/error", func(w http.ResponseWriter, _ *http.Request) {
		expectedID = logging.ErrorID(w, "FILE_DENIED")
		w.WriteHeader(http.StatusForbidden)
	})
	router.Get("/panic", func(http.ResponseWriter, *http.Request) { panic("private panic value") })
	router.Get("/committed-panic", func(w http.ResponseWriter, _ *http.Request) {
		expectedID = logging.ErrorID(w, "FILE_DENIED")
		w.WriteHeader(http.StatusForbidden)
		panic("private panic value")
	})
	router.Get("/stream", func(w http.ResponseWriter, _ *http.Request) {
		require.NoError(t, http.NewResponseController(w).Flush())
		panic(http.ErrAbortHandler)
	})
	for _, tc := range []struct {
		path    string
		status  int
		aborted bool
	}{
		{"/error", http.StatusForbidden, false},
		{"/panic", http.StatusInternalServerError, false},
		{"/committed-panic", http.StatusForbidden, true},
	} {
		w := httptest.NewRecorder()
		output.Reset()
		serve := func() { router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil)) }
		if tc.aborted {
			require.PanicsWithValue(t, http.ErrAbortHandler, serve)
		} else {
			serve()
		}
		res := w.Result()
		require.NoError(t, res.Body.Close())
		require.Equal(t, tc.status, res.StatusCode)
		decoder := json.NewDecoder(bytes.NewReader(output.Bytes()))
		var fields map[string]any
		require.NoError(t, decoder.Decode(&fields))
		require.Equal(t, "request failed", fields["event"])
		require.Equal(t, fields["errorId"], res.Header.Get(logging.ErrorHeader))
		require.Equal(t, tc.path, fields["route"])
		require.Equal(t, http.MethodGet, fields["method"])
		if tc.status == http.StatusForbidden {
			require.Equal(t, expectedID.String(), res.Header.Get(logging.ErrorHeader))
			require.Equal(t, "FILE_DENIED", fields["code"])
		}
		if tc.path == "/error" {
			require.NotContains(t, fields, "stack")
		} else {
			require.Equal(t, true, fields["panic"])
			require.Contains(t, fields["stack"], "TestHTTPErrorPanicAndStreamCommit")
			require.Contains(t, fields["stack"], "http_test.go:")
			require.Equal(t, "HTTP handler panicked", fields["errorMessage"])
			require.NotContains(t, output.String(), "private panic value")
		}
		if tc.aborted {
			var completion map[string]any
			require.NoError(t, decoder.Decode(&completion))
			require.Equal(t, "request completed", completion["event"])
			require.Equal(t, "aborted", completion["outcome"])
		}
	}
	w := httptest.NewRecorder()
	output.Reset()
	require.PanicsWithValue(t, http.ErrAbortHandler, func() {
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/stream", nil))
	})
	require.True(t, w.Flushed)
	require.Empty(t, w.Header().Get(logging.ErrorHeader))
	var fields map[string]any
	decoder := json.NewDecoder(&output)
	require.NoError(t, decoder.Decode(&fields))
	require.False(t, decoder.More())
	require.Equal(t, "request completed", fields["event"])
	require.Equal(t, "aborted", fields["outcome"])
	require.EqualValues(t, http.StatusOK, fields["status"])
	require.NotContains(t, fields, "stack")
}

func TestHTTPPreservesWebSocketUpgrade(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	server := httptest.NewServer(logging.HTTP(zap.New(core), false)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			_ = conn.CloseNow()
		}
	})))
	defer server.Close()
	conn, response, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	if response.Body != nil {
		defer func() { _ = response.Body.Close() }()
	}
	defer func() { _ = conn.CloseNow() }()
	require.Equal(t, http.StatusSwitchingProtocols, response.StatusCode)
	require.NoError(t, uuid.Validate(response.Header.Get(logging.RequestHeader)))
	require.Eventually(t, func() bool { return logs.FilterMessage("request completed").Len() == 1 }, time.Second, time.Millisecond)
	entries := logs.FilterMessage("request completed").All()
	require.Len(t, entries, 1)
	require.EqualValues(t, http.StatusSwitchingProtocols, entries[0].ContextMap()["status"])
}
