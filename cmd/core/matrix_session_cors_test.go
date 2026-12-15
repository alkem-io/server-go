package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/config"
)

func TestEntryCORSIsolatesMatrixSessionPreflight(t *testing.T) {
	t.Parallel()
	gateway, err := matrixclient.NewGateway(nil, nil, "https://platform.test")
	require.NoError(t, err)
	for _, test := range []struct {
		path    string
		origin  string
		headers string
		status  int
		allowed bool
	}{
		{"/_matrix/client/v3/sync", "https://platform.test", "X-Alkemio-Client,X-Alkemio-Client-Instance", http.StatusOK, true},
		{"/_matrix/client/v3/sync", "https://homepage.platform.test", "X-Alkemio-Client,X-Alkemio-Client-Instance", http.StatusForbidden, false},
		{"/_matrix/client/v3/sync", "https://foreign.test", "X-Alkemio-Client,X-Alkemio-Client-Instance", http.StatusForbidden, false},
	} {
		t.Run(test.path+"/"+test.origin, func(t *testing.T) {
			called := false
			h := gateway.Boundary(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
			request := httptest.NewRequest(http.MethodOptions, test.path, nil)
			request.Header.Set("Origin", test.origin)
			request.Header.Set("Access-Control-Request-Method", http.MethodGet)
			request.Header.Set("Access-Control-Request-Headers", test.headers)
			response := httptest.NewRecorder()
			h.ServeHTTP(response, request)
			require.Equal(t, test.status, response.Code, response.Body.String())
			require.False(t, called, "preflight never authenticates or performs an operation")
			if test.allowed {
				require.Equal(t, test.origin, response.Header().Get("Access-Control-Allow-Origin"))
				require.Equal(t, "true", response.Header().Get("Access-Control-Allow-Credentials"))
			} else {
				require.Empty(t, response.Header().Get("Access-Control-Allow-Origin"))
			}
		})
	}
}

func TestEntryCORSAllowsBearerMatrixWebClients(t *testing.T) {
	t.Parallel()
	boundary := entryCORS(config.Identity{PublicBaseURL: "https://platform.test", CORSAllowedOrigins: []string{"https://platform.test"}})
	for _, test := range []struct {
		name, path, origin, method, headers, allowedOrigin string
		status                                             int
		credentials                                        bool
	}{
		{"send", "/_matrix/client/v3/rooms/room/send/m.room.message/txn", "https://element.test", http.MethodPut, "Authorization,Content-Type,X-Requested-With", "*", http.StatusOK, false},
		{"state", "/_matrix/client/v3/rooms/room/state/m.room.name", "https://element.test", http.MethodPut, "Authorization,Content-Type", "*", http.StatusOK, false},
		{"typing", "/_matrix/client/v3/rooms/room/typing/user", "https://element.test", http.MethodPut, "Authorization,Content-Type", "*", http.StatusOK, false},
		{"delete", "/_matrix/client/v3/devices/device", "https://element.test", http.MethodDelete, "Authorization", "*", http.StatusOK, false},
		{"discovery", "/.well-known/matrix/client", "https://element.test", http.MethodGet, "X-Requested-With", "*", http.StatusOK, false},
		{"graphql allowed", "/api/private/graphql", "https://platform.test", http.MethodPost, "Authorization,Content-Type", "https://platform.test", http.StatusOK, true},
		{"graphql foreign", "/api/private/graphql", "https://element.test", http.MethodPost, "Authorization,Content-Type", "", http.StatusOK, false},
		{"graphql put", "/api/private/graphql", "https://platform.test", http.MethodPut, "Authorization", "", http.StatusOK, false},
		{"prefix neighbour", "/_matrix/client-other", "https://element.test", http.MethodPut, "Authorization", "", http.StatusOK, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			h := boundary(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
			request := httptest.NewRequest(http.MethodOptions, test.path, nil)
			request.Header.Set("Origin", test.origin)
			request.Header.Set("Access-Control-Request-Method", test.method)
			request.Header.Set("Access-Control-Request-Headers", test.headers)
			response := httptest.NewRecorder()
			h.ServeHTTP(response, request)
			require.Equal(t, test.status, response.Code, response.Body.String())
			require.False(t, called, "preflight never authenticates or performs an operation")
			require.Equal(t, test.allowedOrigin, response.Header().Get("Access-Control-Allow-Origin"))
			if test.allowedOrigin != "" {
				require.Contains(t, response.Header().Get("Access-Control-Allow-Methods"), test.method)
				for header := range strings.SplitSeq(test.headers, ",") {
					require.Contains(t, response.Header().Get("Access-Control-Allow-Headers"), http.CanonicalHeaderKey(header))
				}
			}
			if test.credentials {
				require.Equal(t, "true", response.Header().Get("Access-Control-Allow-Credentials"))
			} else {
				require.Empty(t, response.Header().Get("Access-Control-Allow-Credentials"))
			}
		})
	}

	t.Run("unauthorized response", func(t *testing.T) {
		h := boundary(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
		request := httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/sync", nil)
		request.Header.Set("Origin", "https://element.test")
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request)
		require.Equal(t, http.StatusUnauthorized, response.Code)
		require.Equal(t, "*", response.Header().Get("Access-Control-Allow-Origin"))
		require.Empty(t, response.Header().Get("Access-Control-Allow-Credentials"))
	})
}
