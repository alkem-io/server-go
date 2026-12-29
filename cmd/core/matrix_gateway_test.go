package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
)

// noHubOrigins is a deployment without innovation hubs: the platform origin alone carries the browser chat.
type noHubOrigins struct{}

func (noHubOrigins) IsHubOrigin(context.Context, string) (bool, error) { return false, nil }

func TestMatrixGatewayKeepsQueryCredentialsOffFileRequests(t *testing.T) {
	t.Parallel()
	gateway, err := matrixclient.NewGateway(nil, nil, "https://platform.test", noHubOrigins{})
	require.NoError(t, err)
	runtime := &matrixRuntime{gateway: gateway, routes: func(chi.Router) {}, peek: func(chi.Router) {}}
	router := chi.NewRouter()
	runtime.mount(router, zap.NewNop())
	for _, path := range []string{
		"/_matrix/client/v1/media/download/platform.test/object?access%5Ftoken=opaque",
		"/_matrix/media/v3/upload?access_token=opaque",
		"/_matrix/media/v3/upload?access_token=opaque;filename=test",
	} {
		request := httptest.NewRequest(http.MethodGet, matrixForwardAuthPath, nil)
		request.Header.Set("X-Forwarded-Uri", path)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		require.Equal(t, http.StatusBadRequest, response.Code)
		require.Contains(t, response.Body.String(), "M_INVALID_PARAM")
		require.Empty(t, response.Header().Get(middleware.ForwardedActorHeader))
	}
	for _, path := range []string{"/_matrix/client/v1/media/config", "/_matrix/media/v3/upload"} {
		request := httptest.NewRequest(http.MethodOptions, path, nil)
		request.Header.Set("Origin", "https://element.test")
		request.Header.Set("Access-Control-Request-Method", http.MethodPost)
		request.Header.Set("Access-Control-Request-Headers", "Authorization")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		require.Less(t, response.Code, http.StatusMultipleChoices)
		require.Equal(t, "*", response.Header().Get("Access-Control-Allow-Origin"))
	}
}

func forwardMatrixTestRequests(admission, destination http.Handler, media bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, chi.NewRouteContext()))
		if r.Method == http.MethodOptions {
			destination.ServeHTTP(w, r)
			return
		}
		auth := r.Clone(context.WithValue(r.Context(), chi.RouteCtxKey, chi.NewRouteContext()))
		auth.Method = http.MethodGet
		auth.URL = &url.URL{Path: matrixForwardAuthPath}
		auth.Body = nil
		auth.Header.Del(middleware.ForwardedActorHeader)
		auth.Header.Del(matrixclient.GatewayIdentityHeader)
		auth.Header.Set("X-Forwarded-Uri", r.URL.RequestURI())
		verdict := httptest.NewRecorder()
		admission.ServeHTTP(verdict, auth)
		for _, cookie := range verdict.Header().Values("Set-Cookie") {
			w.Header().Add("Set-Cookie", cookie)
		}
		if verdict.Code != http.StatusNoContent {
			for _, key := range []string{"Content-Type", "Retry-After", "Access-Control-Allow-Origin", "Vary"} {
				if value := verdict.Header().Get(key); value != "" {
					w.Header().Set(key, value)
				}
			}
			w.WriteHeader(verdict.Code)
			_, _ = w.Write(verdict.Body.Bytes())
			return
		}
		req := r.Clone(r.Context())
		req.Header.Set(middleware.ForwardedActorHeader, verdict.Header().Get(middleware.ForwardedActorHeader))
		req.Header.Set(matrixclient.GatewayIdentityHeader, verdict.Header().Get(matrixclient.GatewayIdentityHeader))
		req.Header.Del("Cookie")
		if media {
			req.Header.Del("Authorization")
			req.Header.Del(matrixclient.GatewayIdentityHeader)
		}
		destination.ServeHTTP(w, req)
	})
}
