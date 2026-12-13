// The OIDC service serves Hydra challenges and Kratos claim stamping.
package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/hydra"
	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/adapter/oidcruntime"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/logging"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := config.LoadOIDCService()
	if err != nil {
		logging.New(os.Stderr, "oidc-service", logging.Settings{}).Error("OIDC configuration", zap.Error(err))
		os.Exit(1)
	}
	logger := logging.New(os.Stdout, "oidc-service", cfg.Logging)
	if err := run(ctx, cfg, logger); err != nil {
		logger.Error("OIDC service", zap.Error(err))
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config.OIDCService, logger *zap.Logger) error {
	database, err := cfg.Database.PoolConfig()
	if err != nil {
		return err
	}
	database.AfterConnect = scope.PrepareConnection
	pool, err := pgxpool.NewWithConfig(ctx, database)
	if err != nil {
		return err
	}
	defer pool.Close()

	source := scope.New(pool)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	lookups := postgres.NewIdentityLookups(scope.NewIdentityQueries(source), store)
	identities := kratos.NewClient(cfg.KratosAdminURL, cfg.KratosPublicURL)
	provider := &app.OIDCProvider{
		BFFClientID: app.OAuthClientID(cfg.ClientID), Hydra: hydra.NewClient(cfg.HydraAdminURL, cfg.Issuer),
		Identity: app.NewLinkedIdentityService(lookups), Sessions: identities, Identities: identities,
		Admission: store, Clients: store.OIDCClients(cfg.Placeholders), Devices: store.DeviceGrants(), Logger: logger,
		KratosLoginURL: cfg.KratosBrowserURL + "/self-service/login/browser", LoginURL: cfg.BrowserBaseURL + "/oidc/login",
	}
	routes, err := oidcruntime.Routes(cfg, provider, logger, os.Stdout)
	if err != nil {
		return err
	}
	server := &http.Server{Addr: cfg.Address, Handler: middleware.NewClientIP(cfg.Proxy).Middleware(routes),
		ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 120 * time.Second}
	return serve(ctx, server)
}

func serve(ctx context.Context, server *http.Server) error {
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		err := server.Shutdown(shutdown)
		if err != nil {
			return errors.Join(err, server.Close())
		}
		<-done
		return nil
	}
}
