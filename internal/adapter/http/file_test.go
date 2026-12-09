package http

import (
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
	"github.com/alkem-io/server-go/internal/domain"
)

func TestContinuationsRejectIncompleteIdentity(t *testing.T) {
	actor := uuid.New()
	for _, identity := range []app.ActingIdentity{{Requester: actor}, {Effective: actor}} {
		require.ErrorIs(t, app.ValidateContinuationIdentity(identity), domain.ErrInvalid)
	}
}

func TestCoreClientDecodesSnapshotConflict(t *testing.T) {
	document, file := uuid.New(), uuid.New()
	input := app.InteractiveDocumentSnapshotRequest{FileID: file}
	var requests atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "/internal/documents/"+document.String()+"/snapshot", r.URL.Path)
		assert.Equal(t, "session", r.Header.Get("X-Alkemio-Document-Session"))
		assert.Equal(t, "1", r.Header.Get("If-Match"))
		var actual app.InteractiveDocumentSnapshotRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&actual))
		assert.Equal(t, input, actual)
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"code":"VERSION_CONFLICT","current_version":2}`)
	}))
	startCoreH2C(t, server)
	t.Cleanup(server.Close)
	client, err := NewFileCoreClient(server.URL, time.Second)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	result, err := client.Snapshot(t.Context(), document, "session", 1, input)
	var refusal *app.FileCoreFailure
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, http.StatusConflict, refusal.Status)
	require.Equal(t, "VERSION_CONFLICT", refusal.Detail.Code)
	require.NotNil(t, refusal.Detail.CurrentVersion)
	require.EqualValues(t, 2, *refusal.Detail.CurrentVersion)
	require.Zero(t, result)
	require.EqualValues(t, 1, requests.Load())
}
