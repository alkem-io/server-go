package matrixclient

import (
	"net/http"

	"github.com/go-chi/cors"

	"github.com/alkem-io/server-go/internal/logging"
)

func BearerBoundary() func(http.Handler) http.Handler {
	return cors.Handler(cors.Options{
		AllowedOrigins: []string{"*"},
		AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		ExposedHeaders: []string{logging.RequestHeader, logging.ErrorHeader},
		AllowedHeaders: []string{"X-Requested-With", "Content-Type", "Authorization"},
	})
}
