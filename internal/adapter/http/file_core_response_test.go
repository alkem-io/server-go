package http

import (
	"context"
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

func TestFileCoreClientPropagatesSnapshotAndRenameTransportOutcomes(t *testing.T) {
	ctx := t.Context()
	document, file := uuid.New(), uuid.New()
	type reply struct {
		status int
		body   string
	}
	var current atomic.Value
	current.Store(reply{status: http.StatusOK})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "session", r.Header.Get("X-Alkemio-Document-Session"))
		response := current.Load().(reply)
		w.WriteHeader(response.status)
		_, _ = io.WriteString(w, response.body)
	}))
	startCoreH2C(t, server)
	t.Cleanup(server.Close)
	client, err := NewFileCoreClient(server.URL, time.Second)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	for _, tc := range []struct{ name, body string }{
		{"invalid JSON", `{"document_id":`},
	} {
		t.Run("snapshot/"+tc.name, func(t *testing.T) {
			current.Store(reply{status: http.StatusOK, body: tc.body})
			result, err := client.Snapshot(ctx, document, "session", 3, app.InteractiveDocumentSnapshotRequest{FileID: file})
			require.Error(t, err)
			require.Zero(t, result, "malformed core response must not become a committed snapshot")
		})
	}
	for _, tc := range []struct{ name, body string }{
		{"invalid JSON", `{"name":`},
	} {
		t.Run("rename/"+tc.name, func(t *testing.T) {
			current.Store(reply{status: http.StatusOK, body: tc.body})
			result, err := client.Rename(ctx, document, "session", nil, app.DocumentRenameRequest{Name: "original"})
			require.Error(t, err)
			require.Zero(t, result)
		})
	}
	current.Store(reply{status: http.StatusBadRequest, body: `{"code":"INVALID_FILE_NAME","message":"reserved"}`})
	_, err = client.Rename(ctx, document, "session", nil, app.DocumentRenameRequest{Name: "reserved"})
	var refused *app.FileCoreFailure
	require.ErrorAs(t, err, &refused)
	require.Equal(t, "INVALID_FILE_NAME", refused.Detail.Code)
	require.Equal(t, "reserved", refused.Detail.Message)
	current.Store(reply{status: http.StatusOK, body: `{"name":"committed"}`})
	renamed, err := client.Rename(ctx, document, "session", nil, app.DocumentRenameRequest{Name: "original"})
	require.NoError(t, err)
	require.Equal(t, "committed", renamed.Name)
}

func TestFileCoreClientCancelsAnInFlightSnapshot(t *testing.T) {
	entered, finished := make(chan struct{}), make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		close(finished)
	}))
	startCoreH2C(t, server)
	t.Cleanup(server.Close)
	client, err := NewFileCoreClient(server.URL, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	result := make(chan error, 1)
	go func(ctx context.Context) {
		_, err := client.Snapshot(ctx, uuid.New(), "session", 0, app.InteractiveDocumentSnapshotRequest{FileID: uuid.New()})
		result <- err
	}(ctx)
	<-entered
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
	<-finished
}
