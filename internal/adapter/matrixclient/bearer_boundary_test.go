package matrixclient

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBearerBoundaryCoversAuthenticatedMediaWithoutCredentialPermission(t *testing.T) {
	called := 0
	handler := BearerBoundary()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		WriteError(w, UnknownToken(false))
	}))
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/_matrix/media/v3/upload"},
		{http.MethodGet, "/_matrix/client/v1/media/download/local/id"},
		{http.MethodGet, "/_matrix/client/v1/media/thumbnail/local/id"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodOptions, tc.path, nil)
			r.Header.Set("Origin", "https://element.other.test")
			r.Header.Set("Access-Control-Request-Method", tc.method)
			r.Header.Set("Access-Control-Request-Headers", "Authorization, Content-Type")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "*", w.Header().Get("Access-Control-Allow-Origin"))
			require.Contains(t, w.Header().Get("Access-Control-Allow-Methods"), tc.method)
			require.Contains(t, w.Header().Get("Access-Control-Allow-Headers"), "Authorization")
			require.Empty(t, w.Header().Get("Access-Control-Allow-Credentials"))
		})
	}
	require.Zero(t, called, "preflight does not run authentication")
	r := httptest.NewRequest(http.MethodGet, "/_matrix/client/v1/media/download/local/id", nil)
	r.Header.Set("Origin", "https://element.other.test")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.Equal(t, "*", w.Header().Get("Access-Control-Allow-Origin"))
	require.Empty(t, w.Header().Get("Access-Control-Allow-Credentials"))
	require.Equal(t, 1, called)
}
