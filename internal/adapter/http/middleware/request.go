// Package middleware carries the HTTP middleware chain shared by the REST
// endpoints and both GraphQL mounts.
package middleware

import (
	"net/http"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/logging"
)

// RequestID is the public request instrumentation boundary.
func RequestID(logger *zap.Logger, next http.Handler) http.Handler {
	return logging.HTTP(logger, false)(next)
}
