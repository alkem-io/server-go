package http

import (
	"context"
	stdhttp "net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

func TestSpacesBFFRouteAssemblyRetainsSessionLifecycle(t *testing.T) {
	h := newBFFHarness(t)
	response := h.login("/spaces")
	require.Equal(t, stdhttp.StatusFound, response.status)
	require.Equal(t, "/spaces", response.header.Get("Location"))
	require.Equal(t, stdhttp.StatusOK, h.get("/api/auth/oidc/id-token-hint").status)
	require.Equal(t, stdhttp.StatusNoContent, h.get("/api/auth/oidc/refresh").status)
	response = h.get("/api/auth/oidc/logout")
	require.Contains(t, []int{stdhttp.StatusFound, stdhttp.StatusNoContent}, response.status)
	require.Equal(t, stdhttp.StatusUnauthorized, h.get("/api/auth/oidc/id-token-hint").status)
}

func TestSpacesIdentityRoutesDoNotMountExcludedSurfaces(t *testing.T) {
	h := newBFFHarness(t)
	for _, test := range []struct{ method, path string }{
		{stdhttp.MethodPost, "/rest/internal/identity/resolve"},
		{stdhttp.MethodGet, "/rest/internal/forward-auth"},
		{stdhttp.MethodPost, "/api/oidc/register"},
		{stdhttp.MethodGet, "/share/token"},
		{stdhttp.MethodPost, "/share/token"},
		{stdhttp.MethodGet, "/.well-known/matrix/client"},
		{stdhttp.MethodGet, "/_matrix/client/v1/auth_metadata"},
		{stdhttp.MethodGet, "/_matrix/client/unstable/org.matrix.msc2965/auth_metadata"},
		{stdhttp.MethodGet, "/api/matrix/_matrix/client/v3/sync"},
	} {
		t.Run(test.path+test.method, func(t *testing.T) {
			request := httptest.NewRequest(test.method, test.path, nil)
			response := httptest.NewRecorder()
			h.srv.Config.Handler.ServeHTTP(response, request)
			require.Equal(t, stdhttp.StatusNotFound, response.Code)
			require.Empty(t, response.Header().Values("Set-Cookie"))
		})
	}
}

func TestSpacesIdentityRoutesRefuseMissingSessionAssembly(t *testing.T) {
	require.ErrorContains(t, Routes(context.Background(), chi.NewRouter(), Deps{}), "session dependencies")
}
