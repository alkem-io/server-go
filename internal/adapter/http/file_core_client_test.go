package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestFileCoreClientUsesH2CAndCanonicalWire(t *testing.T) {
	ctx := context.Background()
	document, file, actor := uuid.New(), uuid.New(), uuid.New()
	var mode atomic.Value
	mode.Store("success")
	var calls atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, 2, r.ProtoMajor)
		if mode.Load() != "success" {
			switch mode.Load() {
			case "redirect":
				http.Redirect(w, r, "/must-not-follow", http.StatusTemporaryRedirect)
			case "conflict":
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, `{"code":"LOCK_CONFLICT","current_lock":"other","current_version":0}`)
			case "denied":
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"code":"FORBIDDEN"}`)
			case "false":
				_, _ = io.WriteString(w, `{"allowed":false}`)
			case "empty":
				w.WriteHeader(http.StatusNoContent)
			case "trailing":
				_, _ = io.WriteString(w, `{"allowed":true} {}`)
			}
			return
		}
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Empty(t, r.Header.Get("X-Alkemio-On-Behalf-Of"))
		switch r.URL.Path {
		case "/internal/authz/file":
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Empty(t, r.Header.Values("Cookie"))
			assert.Empty(t, r.Header.Values("Authorization"))
			var input app.FileAuthzCheckRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&input))
			assert.Equal(t, file, input.File)
			assert.Equal(t, &actor, input.Actor)
			assert.Equal(t, &document, input.Occurrence.Owner)
			assert.Equal(t, "content", *input.Occurrence.Slot)
			_, _ = io.WriteString(w, `{"allowed":true}`)
		default:
			t.Errorf("unexpected core path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	startCoreH2C(t, server)
	defer server.Close()
	client, err := NewFileCoreClient(server.URL, time.Second)
	require.NoError(t, err)
	defer client.Close()
	role := "content"
	access := app.FileAccessRequest{Owner: &document, Slot: &role}
	require.NoError(t, client.FileAccess(ctx, file, access, actor))
	for _, failure := range []string{"redirect", "denied", "false", "empty", "trailing"} {
		t.Run(failure, func(t *testing.T) {
			mode.Store(failure)
			before := calls.Load()
			require.Error(t, client.FileAccess(ctx, file, access, actor))
			require.Equal(t, before+1, calls.Load(), "the private client never follows redirects")
		})
	}
	mode.Store("conflict")
	err = client.FileAccess(ctx, file, access, actor)
	var failure *app.FileCoreFailure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, http.StatusConflict, failure.Status)
	require.Equal(t, "LOCK_CONFLICT", failure.Detail.Code)
	require.Equal(t, "other", *failure.Detail.CurrentLock)
	require.EqualValues(t, 0, *failure.Detail.CurrentVersion)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.Error(t, client.FileAccess(cancelled, file, access, actor))
}

func startCoreH2C(t *testing.T, server *httptest.Server) {
	t.Helper()
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
}
