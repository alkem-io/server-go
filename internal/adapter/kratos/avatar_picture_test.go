package kratos

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func TestAvatarPictureEgress(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("Cookie"))
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/picture", http.StatusFound)
		case "/picture":
			_, _ = w.Write([]byte("abcd"))
		}
	}))
	t.Cleanup(server.Close)

	client := avatarPictureClient()
	require.Equal(t, 10*time.Second, client.Timeout)
	require.Nil(t, client.Jar)
	transport := client.Transport.(*http.Transport)
	require.Nil(t, transport.Proxy)
	_, err := fetchAvatarPicture(t.Context(), client, server.URL+"/picture", 4)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.Zero(t, requests.Load(), "the public-address guard prevents the loopback connection")

	// Use a trusted loopback TLS fixture to exercise the other HTTP guards.
	transport.DialContext = nil
	transport.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	body, err := fetchAvatarPicture(t.Context(), client, server.URL+"/picture", 4)
	require.NoError(t, err)
	require.Equal(t, "abcd", string(body))
	_, err = fetchAvatarPicture(t.Context(), client, server.URL+"/picture", 3)
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = fetchAvatarPicture(t.Context(), client, server.URL+"/empty", 4)
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = fetchAvatarPicture(t.Context(), client, server.URL+"/redirect", 4)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	for _, origin := range []string{
		strings.Replace(server.URL, "https://", "http://", 1),
		strings.Replace(server.URL, "https://", "https://name:secret@", 1),
	} {
		_, err = fetchAvatarPicture(t.Context(), client, origin+"/picture", 4)
		require.ErrorIs(t, err, domain.ErrInvalid)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = fetchAvatarPicture(ctx, client, server.URL+"/picture", 4)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	require.EqualValues(t, 4, requests.Load(), "the redirect target and refused URLs received no request")
}

func TestPublicAvatarAddress(t *testing.T) {
	for _, address := range []string{"93.184.216.34:443", "[2606:4700::1111]:443"} {
		require.NoError(t, publicAvatarAddress("tcp", address, nil))
	}
	for _, address := range []string{
		"not-an-address", "0.1.2.3:443", "127.0.0.1:443", "10.0.0.1:443", "169.254.1.1:443",
		"100.64.1.1:443", "240.0.0.1:443", "[::1]:443", "[fc00::1]:443", "[fe80::1]:443", "[::ffff:127.0.0.1]:443",
	} {
		require.ErrorIs(t, publicAvatarAddress("tcp", address, nil), domain.ErrInvalid, address)
	}
}
