package hydra

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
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

// A 404 still reads as not found to its callers and carries its status for the failure audit.
func TestNotFoundAdminStatusKeepsItsCauseAndStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	err := NewClient(server.URL, server.URL).do(t.Context(), http.MethodDelete, "/admin/oauth2/auth/sessions/login?subject=s", nil, nil)
	require.ErrorIs(t, err, domain.ErrNotFound)
	var status interface{ HTTPStatus() int }
	require.True(t, errors.As(err, &status))
	require.Equal(t, http.StatusNotFound, status.HTTPStatus())
}
