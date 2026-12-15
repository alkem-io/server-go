package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestInternalRouterServesTheFileCheck(t *testing.T) {
	t.Parallel()
	router := internalRouter(nil, zap.NewNop())
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/authz/file", strings.NewReader(`{"file":"not-a-uuid"}`)))
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.JSONEq(t, `{"code":"INVALID"}`, response.Body.String())
	response = httptest.NewRecorder()
	entity := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/authz/entity", strings.NewReader(
		`{"actor":"00000000-0000-0000-0000-00000000000b","entity":"00000000-0000-0000-0000-000000000001","privilege":"READ"}`))
	entity.Header.Set("Authorization", "Bearer must-not-be-resolved")
	router.ServeHTTP(response, entity)
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.JSONEq(t, `{"code":"INVALID"}`, response.Body.String())
	for _, path := range []string{"/internal/authz/check", "/api/files/x"} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(`{}`)))
		require.Equal(t, http.StatusNotFound, response.Code, path)
	}
}
