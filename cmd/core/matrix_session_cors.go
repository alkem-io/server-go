package main

import (
	"net/http"
	"strings"

	"github.com/go-chi/cors"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/logging"
)

func entryCORS(identity config.Identity) func(http.Handler) http.Handler {
	platformCORS := cors.Handler(cors.Options{
		AllowedOrigins:   identity.CORSAllowedOrigins,
		AllowedMethods:   []string{"GET", "POST", "OPTIONS"},
		ExposedHeaders:   []string{logging.RequestHeader, logging.ErrorHeader},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "X-Request-Id"},
		AllowCredentials: true,
	})
	bearerCORS := matrixclient.BearerBoundary()
	return func(next http.Handler) http.Handler {
		bearer, platform := bearerCORS(next), platformCORS(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/_matrix/client" || strings.HasPrefix(r.URL.Path, "/_matrix/client/") ||
				r.URL.Path == "/.well-known/matrix/client" || r.URL.Path == "/api/oidc/register" {
				bearer.ServeHTTP(w, r)
				return
			}
			platform.ServeHTTP(w, r)
		})
	}
}
