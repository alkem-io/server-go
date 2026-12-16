package http

import (
	"context"
	stdhttp "net/http"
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

func TestSpacesIdentityRoutesRefuseMissingSessionAssembly(t *testing.T) {
	require.ErrorContains(t, Routes(context.Background(), chi.NewRouter(), Deps{}), "session dependencies")
}
