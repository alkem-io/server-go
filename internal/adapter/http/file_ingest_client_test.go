package http_test

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestFileIngestClientReadsAndVerifiesImmutableBytes(t *testing.T) {
	const body = "native snapshot"
	hash := sha256.Sum256([]byte(body))
	var status atomic.Int64
	status.Store(http.StatusOK)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, 2, r.ProtoMajor)
		assert.Equal(t, fmt.Sprintf("GET /internal/blob/%x/content", hash), r.Method+" "+r.URL.Path)
		assert.Empty(t, r.Header.Get("Authorization"))
		w.WriteHeader(int(status.Load()))
		_, _ = io.WriteString(w, body)
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	client := httpadapter.NewFileIngestClient(server.URL)
	got, err := client.ReadBlob(t.Context(), hash, int64(len(body)))
	require.NoError(t, err)
	require.Equal(t, body, string(got))
	_, err = client.ReadBlob(t.Context(), hash, int64(len(body)+1))
	require.ErrorContains(t, err, "hash or size mismatch")
	for code, want := range map[int64]error{http.StatusNotFound: domain.ErrNotFound, http.StatusBadGateway: domain.ErrUnavailable} {
		status.Store(code)
		_, err := client.ReadBlob(t.Context(), hash, int64(len(body)))
		require.ErrorIs(t, err, want)
	}
	server.Close()
	_, err = client.ReadBlob(t.Context(), hash, int64(len(body)))
	require.ErrorIs(t, err, domain.ErrUnavailable)
	badOrigin := httpadapter.NewFileIngestClient("http://[invalid")
	_, err = badOrigin.ReadBlob(t.Context(), hash, int64(len(body)))
	require.Error(t, err)
}

func TestFileIngestClientSendsTrustedMultipartCreate(t *testing.T) {
	stored, owner := uuid.New(), uuid.New()
	var status atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, 2, r.ProtoMajor)
		assert.Equal(t, "POST /internal/file", r.Method+" "+r.URL.Path)
		assert.Empty(t, r.Header.Get("Authorization"))
		parts, err := r.MultipartReader()
		require.NoError(t, err)
		fields := map[string]string{}
		for {
			part, err := parts.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
			value, err := io.ReadAll(part)
			require.NoError(t, err)
			if part.FormName() == "file" {
				assert.Equal(t, "text/csv", part.Header.Get("Content-Type"))
				assert.Equal(t, "Sheet.csv", part.FileName())
			}
			fields[part.FormName()] = string(value)
		}
		assert.Equal(t, map[string]string{"displayName": "Sheet.csv", "storageBucketId": owner.String(), "createdBy": owner.String(),
			"temporaryLocation": "true", "allowedMimeTypes": "text/csv", "file": "a,b"}, fields)
		code := int(status.Load())
		if code == http.StatusTemporaryRedirect {
			w.Header().Set("Location", "/internal/file")
		}
		w.WriteHeader(code)
		if code == http.StatusCreated {
			_ = json.NewEncoder(w).Encode(map[string]uuid.UUID{"id": stored})
		}
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	file := app.InternalFileCreate{Bucket: owner, Creator: owner, Name: "Sheet.csv", MIME: "text/csv", Temporary: true}
	client := httpadapter.NewFileIngestClient(server.URL)

	status.Store(http.StatusCreated)
	result, err := client.Ingest(t.Context(), file, []byte("a,b"))
	require.NoError(t, err)
	require.Equal(t, stored, result)
	for code, sentinel := range map[int]error{http.StatusBadRequest: domain.ErrInvalid, http.StatusRequestEntityTooLarge: domain.ErrInvalid,
		http.StatusUnsupportedMediaType: domain.ErrInvalid, http.StatusForbidden: domain.ErrForbidden, http.StatusNotFound: domain.ErrNotFound,
		http.StatusServiceUnavailable: domain.ErrUnavailable} {
		status.Store(int64(code))
		_, err := client.Ingest(t.Context(), file, []byte("a,b"))
		require.ErrorIs(t, err, sentinel, "status %d", code)
	}
	status.Store(http.StatusTemporaryRedirect)
	_, err = client.Ingest(t.Context(), file, []byte("a,b"))
	require.ErrorContains(t, err, "unexpected status")
	server.Close()
	_, err = client.Ingest(t.Context(), file, []byte("a,b"))
	require.ErrorIs(t, err, domain.ErrUnavailable)
}

func TestFileIngestClientRejectsInvalidSuccessResponses(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		switch r.URL.Path {
		case "/malformed/internal/file":
			_, _ = io.WriteString(w, "{")
		case "/missing/internal/file":
			_, _ = io.WriteString(w, "{}")
		}
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	for _, shape := range []string{"malformed", "missing"} {
		client := httpadapter.NewFileIngestClient(server.URL + "/" + shape)
		id, err := client.Ingest(t.Context(), app.InternalFileCreate{}, nil)
		require.Error(t, err)
		require.Equal(t, uuid.Nil, id)
	}
	client := httpadapter.NewFileIngestClient("http://[invalid")
	id, err := client.Ingest(t.Context(), app.InternalFileCreate{}, nil)
	require.Error(t, err)
	require.Equal(t, uuid.Nil, id)
}

// File's answers are read whole and waited for under the caller's context only: JSON replies above the 1 MiB once read,
// and answers slower than the 10 s (token, ingest, blob) and 1 s (preview) deadlines once applied, succeed.
func TestFileContainerClientsTakeLargeAndSlowAnswers(t *testing.T) {
	t.Parallel()
	const blob = "native snapshot"
	hash, stored, document, padding := sha256.Sum256([]byte(blob)), uuid.New(), uuid.New(), strings.Repeat("p", 1<<20)
	expires := time.Now().Add(time.Hour).UnixMilli()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, slow := strings.CutPrefix(r.URL.Path, "/slow")
		if slow {
			select {
			case <-time.After(10*time.Second + 500*time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		path, quota := strings.CutPrefix(path, "/quota")
		switch {
		case path == "/internal/wopi/token":
			_, _ = fmt.Fprintf(w, `{"accessToken":"token","accessTokenTTL":%d,"wopiSrc":"src","editorUrl":"editor","padding":%q}`, expires, padding)
		case path == "/internal/file" && quota:
			w.WriteHeader(http.StatusConflict)
			_, _ = fmt.Fprintf(w, `{"error":"storage_quota_exceeded","padding":%q}`, padding)
		case path == "/internal/file":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"id":%q,"padding":%q}`, stored, padding)
		case path == fmt.Sprintf("/internal/blob/%x/content", hash):
			_, _ = io.WriteString(w, blob)
		case path == "/internal/wopi/documents/"+document.String()+"/refresh-preview":
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	file := app.InternalFileCreate{Bucket: stored, Creator: stored, Name: "Sheet.csv", MIME: "text/csv"}
	calls := map[string]func(*testing.T, string){
		"token": func(t *testing.T, origin string) {
			token, err := httpadapter.NewWOPIEditorClient(origin).IssueToken(t.Context(), app.WOPITokenRequest{Actor: stored, File: stored})
			require.NoError(t, err)
			require.Equal(t, app.WOPIToken{AccessToken: "token", WOPISrc: "src", EditorURL: "editor", ExpiresAt: time.UnixMilli(expires).UTC()}, token)
		},
		"preview": func(t *testing.T, origin string) {
			require.NoError(t, httpadapter.NewWOPIEditorClient(origin).SchedulePreview(t.Context(), document))
		},
		"ingest": func(t *testing.T, origin string) {
			id, err := httpadapter.NewFileIngestClient(origin).Ingest(t.Context(), file, []byte("a,b"))
			require.NoError(t, err)
			require.Equal(t, stored, id)
		},
		"quota": func(t *testing.T, origin string) {
			_, err := httpadapter.NewFileIngestClient(origin+"/quota").Ingest(t.Context(), file, []byte("a,b"))
			require.ErrorIs(t, err, app.ErrFileQuota)
		},
		"blob": func(t *testing.T, origin string) {
			got, err := httpadapter.NewFileIngestClient(origin).ReadBlob(t.Context(), hash, int64(len(blob)))
			require.NoError(t, err)
			require.Equal(t, blob, string(got))
		},
	}
	for _, origin := range []string{server.URL, server.URL + "/slow"} {
		for name, call := range calls {
			t.Run(name+strings.TrimPrefix(origin, server.URL), func(t *testing.T) {
				t.Parallel()
				call(t, origin)
			})
		}
	}
}

// A health probe that File does not answer within its limit reports the save service unavailable, and the log names
// the limit, its value and the elapsed time.
func TestWOPIHealthProbeLimitIsLoggedWithItsValueAndElapsedTime(t *testing.T) {
	t.Parallel()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	core, logs := observer.New(zap.WarnLevel)
	require.False(t, httpadapter.NewWOPIEditorClient(server.URL).Available(app.WithRequestLogger(t.Context(), zap.New(core))))
	entries := logs.FilterMessage("WOPI health probe stopped at its limit; save service reported unavailable").All()
	require.Len(t, entries, 1)
	fields := entries[0].ContextMap()
	require.Equal(t, 6*time.Second, fields["limit"])
	require.GreaterOrEqual(t, fields["elapsed"], 6*time.Second)
}
