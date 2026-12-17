package matrixclient

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWebClientBoundaryRequiresExactlyOneWebClientHeader(t *testing.T) {
	for _, test := range []struct {
		name    string
		method  string
		headers http.Header
		status  int
	}{
		{"web client", "GET", nil, http.StatusOK},
		{"instance header is not read", "GET", http.Header{"X-Alkemio-Client-Instance": {"not-a-uuid"}}, http.StatusOK},
		{"simple post", "POST", http.Header{"X-Alkemio-Client": nil}, http.StatusForbidden},
		{"wrong client", "GET", http.Header{"X-Alkemio-Client": {"external"}}, http.StatusForbidden},
		{"duplicate client", "GET", http.Header{"X-Alkemio-Client": {"web", "web"}}, http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			h := webClientBoundary(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusOK)
			}))
			request := httptest.NewRequest(test.method, "/_matrix/client/v3/account/whoami", nil)
			request.Header.Set("X-Alkemio-Client", "web")
			for key, values := range test.headers {
				request.Header[key] = values
			}
			response := httptest.NewRecorder()
			h.ServeHTTP(response, request)
			require.Equal(t, test.status, response.Code, response.Body.String())
			require.Equal(t, test.status == http.StatusOK, called, "refused requests never reach authentication or an operation")
			if test.status != http.StatusOK {
				require.Contains(t, response.Body.String(), "errcode")
			}
		})
	}
}

func TestSessionBoundaryRefusesUnusableConfiguredOrigins(t *testing.T) {
	for _, origin := range []string{"", "://", "https://", "https://*.test", "https://user@platform.test", "https://platform.test/path", "https://platform.test?query=1", "https://platform.test#fragment", "ftp://platform.test"} {
		_, err := NewGateway(nil, nil, origin)
		require.Error(t, err, origin)
	}
}
