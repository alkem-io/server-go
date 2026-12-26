package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/config"
)

// oneHubOrigin is a single registered innovation hub address.
type oneHubOrigin string

func (h oneHubOrigin) IsHubOrigin(_ context.Context, origin string) (bool, error) {
	return origin == string(h), nil
}

// A browser preflights only a request to another origin, and the session path admits a request only on its own address
// with that address's own Origin, so every preflight a browser sends it is refused before it authenticates, and none
// gets a CORS grant (#327). Each row sends the preflight to the address it names.
func TestEntryCORSIsolatesMatrixSessionPreflight(t *testing.T) {
	t.Parallel()
	gateway, err := matrixclient.NewGateway(nil, nil, "https://platform.test", oneHubOrigin("https://hub.platform.test"))
	require.NoError(t, err)
	for _, tc := range []struct{ name, target, origin string }{
		{"another site on the platform address", "https://platform.test", "https://foreign.test"},
		{"a platform subdomain page on the platform address", "https://platform.test", "https://homepage.platform.test"},
		{"the platform page on a registered hub's address", "https://hub.platform.test", "https://platform.test"},
		{"the platform page on an address outside the platform domain", "https://core.internal", "https://platform.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			h := gateway.Boundary(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
			request := httptest.NewRequest(http.MethodOptions, tc.target+"/_matrix/client/v3/sync", nil)
			request.Header.Set("Origin", tc.origin)
			request.Header.Set("Access-Control-Request-Method", http.MethodGet)
			request.Header.Set("Access-Control-Request-Headers", "X-Alkemio-Client")
			response := httptest.NewRecorder()
			h.ServeHTTP(response, request)
			require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
			require.False(t, called, "preflight never authenticates or performs an operation")
			require.Empty(t, response.Header().Get("Access-Control-Allow-Origin"))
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
