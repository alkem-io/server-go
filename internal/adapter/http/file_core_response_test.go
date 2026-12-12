package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestFileCoreClientCancelsAnInFlightRequest(t *testing.T) {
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
		result <- client.FileAccess(ctx, uuid.New(), app.FileAccessRequest{}, uuid.New())
	}(ctx)
	<-entered
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
	<-finished
}
