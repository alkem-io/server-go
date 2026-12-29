package reporting

import (
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testWriter(t *testing.T, server *httptest.Server, ca []byte) *writer {
	t.Helper()
	w, err := newWriter(config.Reporting{URL: server.URL, APIKey: "test-key", Index: "contribution-events-phoenix-test", CACert: ca})
	require.NoError(t, err)
	return w
}

// requireNoAddress asserts a transport error quotes no part of the request URL.
func requireNoAddress(t *testing.T, err error, server *httptest.Server) {
	t.Helper()
	for _, part := range []string{server.Listener.Addr().String(), "127.0.0.1", "contribution-events-phoenix-test", "phoenix:test:7:TYPE", "http"} {
		require.NotContains(t, err.Error(), part)
	}
}

func TestElasticCreate(t *testing.T) {
	t.Run("201 is written, with the create-only request", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPut, r.Method)
			require.Equal(t, "/contribution-events-phoenix-test/_create/phoenix:sandbox:7:TYPE/x", r.URL.Path)
			require.Equal(t, "/contribution-events-phoenix-test/_create/phoenix:sandbox:7:TYPE%2Fx", r.URL.EscapedPath(), "the id is one escaped segment")
			require.Equal(t, "ApiKey test-key", r.Header.Get("Authorization"))
			require.Equal(t, "application/json", r.Header.Get("Content-Type"))
			body, _ := io.ReadAll(r.Body)
			require.JSONEq(t, `{"type":"TYPE"}`, string(body))
			w.WriteHeader(http.StatusCreated)
		}))
		defer server.Close()
		require.NoError(t, testWriter(t, server, nil).create(t.Context(), "phoenix:sandbox:7:TYPE/x", []byte(`{"type":"TYPE"}`)))
	})
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   []string
	}{
		{"409 already written", http.StatusConflict, `{}`, nil},
		{"400 keeps only the error type", http.StatusBadRequest,
			`{"error":{"type":"mapper_parsing_exception","reason":"failed to parse field [name] with value [Secret Name]"}}`, []string{"400", "mapper_parsing_exception"}},
		{"500 without JSON", http.StatusInternalServerError, `<html>Secret Name</html>`, []string{"500"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			err := testWriter(t, server, nil).create(t.Context(), "id", []byte(`{}`))
			if tc.want == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, part := range tc.want {
				require.Contains(t, err.Error(), part)
			}
			require.NotContains(t, err.Error(), "Secret Name")
			require.NotContains(t, err.Error(), "test-key")
		})
	}
	t.Run("a hung call ends with the caller's context", func(t *testing.T) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusCreated)
		}))
		defer server.Close()
		defer close(release)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		err := testWriter(t, server, nil).create(ctx, "phoenix:test:7:TYPE", []byte(`{}`))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		requireNoAddress(t, err, server)
	})
	t.Run("a slow write is waited for", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			slow := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-time.After(12 * time.Second):
				}
				return &http.Response{StatusCode: http.StatusCreated, Body: http.NoBody, Request: r}, nil
			})
			w := &writer{base: "http://elasticsearch.test/contribution-events/_create/", key: "test-key", client: &http.Client{Transport: slow}}
			require.NoError(t, w.create(t.Context(), "phoenix:test:7:TYPE", []byte(`{}`)), "a write that takes twelve seconds is written")
		})
	})
	t.Run("a transport failure names neither the address nor the document", func(t *testing.T) {
		dropped := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
		}))
		defer dropped.Close()
		closed := httptest.NewServer(http.NotFoundHandler())
		refused := testWriter(t, closed, nil)
		closed.Close()
		for server, w := range map[*httptest.Server]*writer{dropped: testWriter(t, dropped, nil), closed: refused} {
			err := w.create(t.Context(), "phoenix:test:7:TYPE", []byte(`{}`))
			require.Error(t, err)
			requireNoAddress(t, err, server)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := testWriter(t, dropped, nil).create(ctx, "phoenix:test:7:TYPE", []byte(`{}`))
		require.ErrorIs(t, err, context.Canceled, "a cancelled call stays a cancellation")
		requireNoAddress(t, err, dropped)
	})
	t.Run("TLS is verified against the configured CA, never skipped", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) }))
		defer server.Close()
		ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
		require.NoError(t, testWriter(t, server, ca).create(t.Context(), "id", []byte(`{}`)))
		require.Error(t, testWriter(t, server, nil).create(t.Context(), "id", []byte(`{}`)), "an untrusted certificate fails the write")
	})
	t.Run("no code path skips verification", func(t *testing.T) {
		files, err := filepath.Glob("*.go")
		require.NoError(t, err)
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			source, err := os.ReadFile(file) //nolint:gosec // the package's own sources
			require.NoError(t, err)
			require.NotContains(t, string(source), "InsecureSkipVerify", file)
		}
	})
}
