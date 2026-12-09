package matrixclient

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSessionInstanceBoundaryRequiresAnExactWebTab(t *testing.T) {
	instance := uuid.New()
	for _, test := range []struct {
		name    string
		method  string
		headers http.Header
		status  int
	}{
		{"same origin", "GET", nil, http.StatusOK},
		{"uppercase instance", "GET", http.Header{"X-Alkemio-Client-Instance": {strings.ToUpper(instance.String())}}, http.StatusBadRequest},
		{"simple post", "POST", http.Header{"X-Alkemio-Client": nil}, http.StatusForbidden},
		{"wrong client", "GET", http.Header{"X-Alkemio-Client": {"external"}}, http.StatusForbidden},
		{"duplicate client", "GET", http.Header{"X-Alkemio-Client": {"web", "web"}}, http.StatusForbidden},
		{"missing instance", "GET", http.Header{"X-Alkemio-Client-Instance": nil}, http.StatusBadRequest},
		{"malformed instance", "GET", http.Header{"X-Alkemio-Client-Instance": {"not-a-uuid"}}, http.StatusBadRequest},
		{"nil instance", "GET", http.Header{"X-Alkemio-Client-Instance": {uuid.Nil.String()}}, http.StatusBadRequest},
		{"malformed instance before invalid session", "GET", http.Header{"X-Alkemio-Client-Instance": {"not-a-uuid"}, "Cookie": {"session=invalid"}}, http.StatusBadRequest},
		{"instance shape before client header", "GET", http.Header{"X-Alkemio-Client-Instance": {"not-a-uuid"}, "X-Alkemio-Client": nil}, http.StatusBadRequest},
		{"duplicate instance", "GET", http.Header{"X-Alkemio-Client-Instance": {instance.String(), instance.String()}}, http.StatusBadRequest},
		{"alternate UUID syntax", "GET", http.Header{"X-Alkemio-Client-Instance": {"urn:uuid:" + instance.String()}}, http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			h := SessionInstanceBoundary(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				got, ok := ClientInstanceFrom(r.Context())
				require.True(t, ok)
				require.Equal(t, instance, got)
				w.WriteHeader(http.StatusOK)
			}))
			request := httptest.NewRequest(test.method, "/_matrix/client/v3/account/whoami", nil)
			request.Header.Set("X-Alkemio-Client", "web")
			request.Header.Set("X-Alkemio-Client-Instance", instance.String())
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
