package matrixclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/logging"
)

func TestMatrixDenialDiagnosticsKeepTheHTTPTrace(t *testing.T) {
	var stream bytes.Buffer
	logger := logging.New(&stream, "core", logging.Settings{})
	auth, provider := newAuthFixture()
	auth.Logger = logger
	provider.grantErr = errors.New("synthetic grant failure")
	endpoint := testBearer(auth)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("an unavailable grant lookup must refuse the request")
	}))
	requestID := uuid.New()
	req := httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync", nil)
	req.Header.Set(logging.RequestHeader, requestID.String())
	req.Header.Set("Authorization", "Bearer synthetic-token")
	w := httptest.NewRecorder()
	logging.HTTP(logger, false)(endpoint).ServeHTTP(w, req)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Equal(t, requestID.String(), w.Header().Get(logging.RequestHeader))
	type record struct {
		Event, Message                                            string
		ActorID, CorrelationID, RequestID, HTTPRequestID, ErrorID uuid.UUID
	}
	var diagnostic, failure record
	for _, line := range bytes.Split(bytes.TrimSpace(stream.Bytes()), []byte("\n")) {
		var event record
		require.NoError(t, json.Unmarshal(line, &event))
		switch {
		case event.Message == "matrix device binding unavailable":
			diagnostic = event
		case event.Event == "request failed":
			failure = event
		}
	}
	require.NotEmpty(t, diagnostic.Message, "Matrix denial diagnostic")
	require.NotEmpty(t, failure.Message, "HTTP request failed event")
	want := uuid.NewSHA1(uuid.NameSpaceURL, []byte("alkemio:request-id:"+requestID.String()))
	require.Equal(t, provider.principal.EffectiveID, diagnostic.ActorID)
	require.Equal(t, want, diagnostic.CorrelationID)
	require.Equal(t, want, failure.CorrelationID)
	require.NotEqual(t, uuid.Nil, diagnostic.RequestID)
	require.Equal(t, diagnostic.RequestID, failure.RequestID)
	require.Equal(t, requestID, diagnostic.HTTPRequestID)
	require.Equal(t, requestID, failure.HTTPRequestID)
	require.Equal(t, failure.ErrorID.String(), w.Header().Get(logging.ErrorHeader))
	require.NotContains(t, stream.String(), "synthetic-token")
}
