package collab_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/collab"
)

// An encoded memo state above the 1 MiB once cut is copied whole.
func TestEncodeMemoReturnsAStateAboveOneMiB(t *testing.T) {
	t.Parallel()
	state := bytes.Repeat([]byte{0xa5}, 3<<19)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(state) }))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	got, err := collab.NewWhiteboardEditor(server.URL).EncodeMemo(t.Context(), "# memo")
	require.NoError(t, err)
	require.Equal(t, state, got)
}
