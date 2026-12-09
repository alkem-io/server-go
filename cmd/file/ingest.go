package main

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/wopi"
	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/logging"
)

// internalRoutes mounts the moved WOPI token and readiness endpoints.
func internalRoutes(r chi.Router, documents *wopi.Service) {
	if documents != nil {
		r.Post("/internal/wopi/token", documents.Token.ServeHTTP)
		r.Get("/internal/wopi/health", documents.Health.ServeHTTP)
		r.Post("/internal/wopi/documents/{id}/refresh-preview", documents.SchedulePreviewRequest)
	}
}

// newHTTPServer is file-service's server (cmd/server/app.go newHTTPServer, e1f7f37) for both listeners: HTTP/1 and
// unencrypted HTTP/2 for in-cluster clients; a 30 s read cap that the upload and ingest bodies
// replace with a rolling deadline on every read (progressReader); no absolute write timeout, which would cut a healthy long
// download, the routers' rolling write-idle deadline bounding responses instead; 120 s idle and a 1 MiB header cap.
func newHTTPServer(address string, handler http.Handler) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{Addr: address, Handler: handler, Protocols: protocols, HTTP2: &http.HTTP2Config{MaxConcurrentStreams: 100},
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 120 * time.Second, MaxHeaderBytes: 1 << 20}
}

func serveChain(r chi.Router, logger *zap.Logger, trusted bool) {
	r.Use(logging.HTTP(logger, trusted))
	r.Use(httpadapter.ResponseWriteDeadline)
}
