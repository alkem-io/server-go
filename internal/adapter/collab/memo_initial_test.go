package collab_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/collab"
	"github.com/alkem-io/server-go/internal/app"
)

// Collab's answers are read whole and waited for under the caller's context only: an encoded memo state above the 1 MiB
// once cut copies whole, and an edit answered after the 12 s the client once allowed lands.
func TestCollabClientTakesLargeAndSlowAnswers(t *testing.T) {
	t.Parallel()
	state := bytes.Repeat([]byte{0xa5}, 3<<19)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/memos/initial-state" {
			_, _ = w.Write(state)
			return
		}
		select {
		case <-time.After(12*time.Second + 500*time.Millisecond):
			_, _ = io.WriteString(w, `{"outcome":"durable-success"}`)
		case <-r.Context().Done():
		}
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	editor := collab.NewWhiteboardEditor(server.URL)
	t.Run("a memo state above 1 MiB", func(t *testing.T) {
		t.Parallel()
		got, err := editor.EncodeMemo(t.Context(), "# memo")
		require.NoError(t, err)
		require.Equal(t, state, got)
	})
	t.Run("an edit answered after 12 s", func(t *testing.T) {
		t.Parallel()
		result, err := editor.EditWhiteboard(t.Context(), uuid.New(), app.WhiteboardEdit{})
		require.NoError(t, err)
		require.Equal(t, app.WhiteboardEditSuccess, result.Outcome)
	})
}
