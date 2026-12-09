package main

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/logging"
)

func mountCoreInternalGateway(router chi.Router, cfg *config.Config, authCfg middleware.AuthConfig,
	store *postgres.Store, uploads *app.UploadService, matrix *matrixRuntime, graphql http.Handler, logger *zap.Logger,
) error {
	if err := mountCoreMatrixMedia(router, cfg, store, uploads, logger); err != nil {
		return logging.Diagnostic("mount internal Matrix media").Wrap(err)
	}
	if matrix != nil {
		matrix.mount(router, logger)
	}
	mountApplicationGateway(router, cfg, authCfg, graphql, logger)
	return nil
}

func mountCoreMatrixMedia(router chi.Router, cfg *config.Config, store *postgres.Store, uploads *app.UploadService, logger *zap.Logger,
) error {
	if cfg.Matrix.ServerName == "" {
		return nil
	}
	if uploads == nil {
		return logging.Diagnostic("upload service is required for Matrix media")
	}
	verifier, ok := uploads.Signer.(app.MatrixUploadCompletionVerifier)
	if !ok {
		return logging.Diagnostic("upload token verifier is required for Matrix media")
	}
	service := &app.MatrixMediaService{Repository: store, Uploads: uploads, Verifier: verifier}
	routes := matrixclient.CoreMediaRoutes{
		Service: service, IDs: matrixclient.MatrixIDs{Server: cfg.Matrix.ServerName},
		Logger: logger, MaxRequestBytes: cfg.Matrix.MaxRequestBytes,
	}
	routes.Mount(router, middleware.ForwardedActor)
	return nil
}
