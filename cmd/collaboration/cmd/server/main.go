package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/app"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/config"
	sharedconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/logging"
)

func run(ctx context.Context) int {
	logging.DiscardStandardLogs()
	cfg, err := config.Load()
	if err != nil {
		logging.New(os.Stdout, "collaboration", logging.Settings{}).Error("failed to load config", zap.Error(err))
		return 1
	}
	logger := logging.New(os.Stdout, "collaboration", cfg.Logging)
	defer func() { _ = logger.Sync() }()
	restoreLogger := zap.ReplaceGlobals(logger)
	defer restoreLogger()
	cfg.Unknown.Log(logger)

	stopTracing, err := sharedconfig.StartTracing(ctx, "collaboration", logger)
	if err != nil {
		logger.Error("failed to start tracing", zap.Error(err))
		return 1
	}
	defer stopTracing()

	application, err := app.New(ctx, cfg, logger)
	if err != nil {
		logger.Error("failed to assemble service", zap.Error(err))
		return 1
	}
	defer application.Close()
	logger.Info("collaboration core wired",
		zap.String("fanout", string(cfg.HubMode)),
		zap.String("metadata_store", string(cfg.MetadataStore)),
		zap.String("checkpoint_store", string(cfg.CheckpointStore)),
		zap.String("auth_mode", string(cfg.AuthMode)),
		zap.String("authz_mode", string(cfg.AuthZMode)),
	)

	srv := newHTTPServer(cfg.Port, application.Handler)
	private := newPrivateHTTPServer(cfg.MemoMarkdownAddr, logging.HTTP(logger, true)(application.MemoHandler))

	errCh := make(chan error, 2)
	go serve(srv, logger, errCh)
	go serve(private, logger, errCh)

	exitCode := 0
	select {
	case <-ctx.Done():
		logger.Info("shutting down")
	case err := <-errCh:
		logger.Error("server failed", zap.Error(err))
		exitCode = 1
	}

	// Stop accepting new connections, then release every live room (persisting a
	// final snapshot per room) via application.Close so in-flight edits survive.
	_ = private.Close()
	shutdownServer(ctx, srv, logger)
	logger.Info("server stopped")
	return exitCode
}

func serve(srv *http.Server, logger *zap.Logger, errCh chan<- error) {
	logger.Info("listener starting", zap.String("addr", srv.Addr))
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		errCh <- fmt.Errorf("listen %s: %w", srv.Addr, err)
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx)
	stop()
	os.Exit(code)
}
