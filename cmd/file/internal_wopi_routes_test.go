package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/wopi"
)

// TestTheInternalListenerServesCoresWOPICalls: with the WOPI service running, core's token issue (openDocument) and the
// readiness answer (saveServiceAvailable) are on the internal listener; without it, neither route exists.
func TestTheInternalListenerServesCoresWOPICalls(t *testing.T) {
	answer := func(status int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
	}
	call := func(r chi.Router, method, path string) int {
		recorder := httptest.NewRecorder()
		r.ServeHTTP(recorder, httptest.NewRequest(method, path, nil))
		return recorder.Code
	}
	running := chi.NewRouter()
	internalRoutes(running, &wopi.Service{Token: answer(http.StatusCreated), Health: answer(http.StatusAccepted)})
	require.Equal(t, http.StatusCreated, call(running, http.MethodPost, "/internal/wopi/token"))
	require.Equal(t, http.StatusAccepted, call(running, http.MethodGet, "/internal/wopi/health"))
	absent := chi.NewRouter()
	internalRoutes(absent, nil)
	require.Equal(t, http.StatusNotFound, call(absent, http.MethodPost, "/internal/wopi/token"))
	require.Equal(t, http.StatusNotFound, call(absent, http.MethodGet, "/internal/wopi/health"))
}
