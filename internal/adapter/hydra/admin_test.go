package hydra

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// An unexpected admin answer keeps its message and carries its status, which a support reset's failure audit records.
func TestUnexpectedAdminStatusCarriesTheStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	err := NewClient(server.URL, server.URL).do(t.Context(), http.MethodDelete, "/admin/oauth2/auth/sessions/login?subject=s", nil, nil)
	require.EqualError(t, err, "hydra DELETE /admin/oauth2/auth/sessions/login?subject=s: unexpected status 503")
	var status interface{ HTTPStatus() int }
	require.True(t, errors.As(err, &status))
	require.Equal(t, http.StatusServiceUnavailable, status.HTTPStatus())
}
