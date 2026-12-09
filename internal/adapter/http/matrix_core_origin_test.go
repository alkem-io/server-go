package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app/fileverdict"
)

func TestFileCoreClientRefusesUnsafeConfiguredOrigins(t *testing.T) {
	for _, origin := range []string{"", "https://core.test", "http://", "http://user@core.test", "http://user:password@core.test", "http://core.test?query=credential", "http://core.test#fragment", "http://core.test/internal", "http://core.test//other.test", "http://core.test/%2fother"} {
		client, err := NewFileCoreClient(origin, time.Second)
		require.Error(t, err, origin)
		require.Nil(t, client, origin)
	}
}

func TestMatrixCoreClientPinsEveryOperationToConfiguredAuthority(t *testing.T) {
	file := uuid.New()
	var expectedHost string
	var calls atomic.Int32
	var redirect atomic.Bool
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, expectedHost, r.Host)
		assert.Empty(t, r.URL.RawQuery, "public query metadata cannot select an internal endpoint")
		if redirect.Load() {
			http.Redirect(w, r, "/must-not-follow", http.StatusTemporaryRedirect)
			return
		}
		assert.Equal(t, "gateway-actor", r.Header.Get("X-Alkemio-Request-Context"))
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("Cookie"))
		switch {
		case strings.HasSuffix(r.URL.Path, "/read"):
			_ = json.NewEncoder(w).Encode(fileverdict.MatrixRead{FileID: file, CanRead: true})
		case strings.HasSuffix(r.URL.Path, "/admit"):
			_, _ = w.Write([]byte(`{"intent":"signed-intent"}`))
		case strings.HasSuffix(r.URL.Path, "/complete"):
			_, _ = w.Write([]byte(`{"content_uri":"mxc://alkemio.test/` + file.String() + `"}`))
		case strings.HasSuffix(r.URL.Path, "/config"):
			_, _ = w.Write([]byte(`{"max_upload_bytes":4096}`))
		default:
			t.Errorf("unexpected internal operation %q", r.URL.Path)
		}
	}))
	startCoreH2C(t, server)
	defer server.Close()
	configured, err := url.Parse(server.URL)
	require.NoError(t, err)
	expectedHost = configured.Host
	client, err := NewFileCoreClient(server.URL, time.Second)
	require.NoError(t, err)
	defer client.Close()
	credentials := fileverdict.MatrixRequest{ServerName: "evil.test/../../", MediaID: "//evil.test/locator", ActorContext: "gateway-actor"}
	_, err = client.CheckMatrixMedia(context.Background(), credentials)
	require.NoError(t, err)
	_, err = client.MatrixMediaUploadAdmit(context.Background(), credentials, "application/pdf", 100)
	require.NoError(t, err)
	_, err = client.MatrixMediaUploadComplete(context.Background(), credentials, "signed-intent", file)
	require.NoError(t, err)
	_, err = client.MatrixMediaConfig(context.Background(), credentials)
	require.NoError(t, err)
	require.EqualValues(t, 4, calls.Load())
	redirect.Store(true)
	_, err = client.CheckMatrixMedia(context.Background(), fileverdict.MatrixRequest{})
	require.Error(t, err)
	require.EqualValues(t, 5, calls.Load(), "redirects never forward credentials to another route")
}
