package hydra

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/google/uuid"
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

// A subject's consent sessions are walked to the last page however many pages there are: no page count stops the walk
// short of the end and refuses the revocation.
func TestConsentSessionsWalksEveryPage(t *testing.T) {
	const pages = 1200
	subject := uuid.New()
	ids := make([]uuid.UUID, pages)
	for i := range ids {
		ids[i] = uuid.New()
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page_token"))
		if page+1 < pages {
			w.Header().Set("Link", fmt.Sprintf(`</admin/oauth2/auth/sessions/consent?page_token=%d&subject=%s>; rel="next"`, page+1, subject))
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{"consent_request": map[string]any{"consent_request_id": ids[page]}}})
	}))
	t.Cleanup(server.Close)
	got, err := NewClient(server.URL, server.URL).ConsentSessions(t.Context(), subject)
	require.NoError(t, err)
	require.Equal(t, ids, got)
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
