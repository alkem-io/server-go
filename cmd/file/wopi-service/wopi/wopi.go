// Package wopi composes the imported WOPI service inside the file container: the imported services, handlers and
// router as its own cmd/server built them, with only the adapters replaced: authorization asks core's check routes, files
// come from the canonical rows and storage, tokens live in core's database, and previews and locks live on the document.
package wopi

import (
	"context"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	wopihttp "github.com/alkem-io/server-go/cmd/file/wopi-service/internal/adapter/inbound/http"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/adapter/outbound/canonical"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/adapter/outbound/collabora"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/adapter/outbound/coreauth"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/adapter/outbound/postgres"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/service"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

// Deps are what the file container hands the WOPI service.
type Deps struct {
	Config          config.WOPI
	Pool            *pgxpool.Pool
	Download        *app.FileDownloadService
	Ingest          *app.FileIngestService
	Renames         *app.FileRenameService
	Events          *app.DocumentEventService
	Documents       app.ContentDocuments
	Previews        app.OfficePreviewRepository
	System          uuid.UUID
	CoreInternalURL string
	Logger          *zap.Logger
}

// Service is the mounted WOPI service: its router and the background loops it starts.
type Service struct {
	Router http.Handler
	// Token is core's internal token issue (POST /internal/wopi/token on the internal listener), the actor in its body.
	Token http.Handler
	// Health is the imported readiness answer core's saveServiceAvailable asks (GET /internal/wopi/health), as legacy's
	// server asked wopi-service's /health.
	Health         http.Handler
	previews       chan previewRequest // to the dispatcher
	stopped        chan struct{}       // closed when the dispatcher ends, or at once when no renderer exists
	refreshPreview func(context.Context, previewRequest) error
	logger         *zap.Logger
	start          func(context.Context)
	collabora      *collabora.ThumbnailClient
}

// Start runs the imported cleanup and contribution loops and starts priming the discovery cache, as cmd/server did; it
// returns without waiting for Collabora.
func (s *Service) Start(ctx context.Context) { s.start(ctx) }

func New(d Deps) *Service {
	cfg, logger := d.Config, d.Logger
	authSvc := coreauth.New(d.CoreInternalURL, d.Documents, d.System)
	stored := *authSvc // re-checks a stored token: every answer is a fresh verdict
	stored.FreshReads = true
	tokenRepo := postgres.NewTokenRepository(d.Pool)
	lockRepo := postgres.NewDocumentLockRepository(d.Pool)
	svc := &Service{previews: make(chan previewRequest), stopped: make(chan struct{}), logger: logger, collabora: collabora.NewThumbnailClient(cfg.CollaboraURL)}
	fileSvc := canonical.New(d.Pool, d.Download, d.Ingest, d.System)
	fileSvc.OnSave = func(id uuid.UUID) { svc.SchedulePreview(uuid.Nil, id) }
	publisher := canonical.NewPublisher(fileSvc, d.Renames, d.Events)
	discovery := service.NewDiscoveryService(collabora.NewDiscoveryClient(cfg.CollaboraURL), logger)
	callback := cfg.CallbackURL
	if callback == "" {
		callback = cfg.BaseURL
	}
	token := service.NewTokenService(tokenRepo, fileSvc, wopihttp.TokenIssueAuth{AuthService: authSvc},
		&stored, discovery,
		cfg.TokenSecret, cfg.BaseURL, callback, logger)
	wopiSvc := service.NewWOPIService(fileSvc, lockRepo, cfg.BaseURL, cfg.FrontendOrigin, logger)
	cleanup := service.NewCleanupService(tokenRepo, lockRepo, logger)
	contribution := service.NewContributionWindow(publisher, cfg.ContributionWindow, logger)
	health := wopihttp.NewHealthHandler(d.Pool, nil, discovery, logger)
	router := wopihttp.NewRouter(wopihttp.RouterDeps{
		TokenSvc:         token,
		DiscoverySvc:     discovery,
		TokenHandler:     wopihttp.NewTokenHandler(token, logger),
		WOPIHandler:      wopihttp.NewWOPIHandler(wopiSvc, contribution, publisher, logger),
		HealthHandler:    health,
		DiscoveryHandler: wopihttp.NewDiscoveryHandler(discovery, logger),
		ContributionWnd:  contribution,
		ProofValidation:  cfg.ProofValidation,
		RenameAuth:       authSvc,
		Logger:           logger,
	})
	svc.Router, svc.Token, svc.Health = router, wopihttp.StatedActorMiddleware(wopihttp.NewTokenHandler(token, logger)), health
	if d.Previews != nil {
		previews := &app.OfficePreviewService{Repository: d.Previews, Files: d.Download, Ingest: d.Ingest, System: d.System}
		svc.refreshPreview = boundedRefresh(previewRefresher(previews, svc.collabora), app.BlobObjectTimeout)
	} else {
		close(svc.stopped) // no renderer: SchedulePreview returns at once
	}
	svc.start = func(ctx context.Context) {
		go cleanup.Start(ctx)
		go contribution.Start(ctx)
		if svc.refreshPreview != nil {
			work := make(chan previewRequest)
			go dispatchPreviews(ctx, svc.previews, work, svc.stopped)
			for range 2 { // The moved WOPI renderer admits at most two active renders.
				go renderPreviews(ctx, work, svc.refreshPreview, logger)
			}
		}
		// Primed beside startup, not before it: a Collabora that accepts the request and never answers holds this fetch until
		// the context ends, and the listeners must not wait for it. A request that finds the cache cold fetches on its own.
		go func() {
			if _, err := discovery.GetDiscovery(ctx); err != nil {
				logger.Warn("failed to prime the WOPI discovery cache", zap.Error(err))
			}
		}()
	}
	return svc
}
