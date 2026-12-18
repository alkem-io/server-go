package app

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/antst/go-yjs/backend"

	"github.com/alkem-io/server-go/internal/fileref"

	"github.com/antst/go-yjs/backend/hub"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/antst/go-yjs/backend/persistence"

	httpAdapter "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/inbound/http"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/inbound/ws"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/auth/authzeval"
	authheader "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/auth/header"
	authopen "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/auth/open"
	hubredis "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/hub/redis"
	metainmem "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/metadatastore/inmemory"
	metapostgres "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/metadatastore/postgres"
	persistfileservice "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/persistence/fileservice"
	persistinprocess "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/persistence/inprocess"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/outbound/persistence/metapointer"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/config"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/port"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service"
	corehttp "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	coreconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/logging"
)

// App is the assembled, ready-to-serve collaboration service: the HTTP handler
// (operational endpoints + the collaboration WebSocket + the optional no-bus
// document-create REST endpoint, tests/local) bound to a started room Manager,
// plus a Close that releases every live room and tears down the backends that
// hold connections.
type App struct {
	// Handler is the chi router serving /healthz, /metrics, /collab/{id} (WS),
	// and the optional no-bus document-create REST endpoint (tests/local).
	Handler http.Handler
	// MemoHandler serves saved memo Markdown only on the private listener.
	MemoHandler http.Handler
	// Manager is the started room registry; the lifecycle consumer and the REST
	// API drive it. Exposed for the e2e suite to assert room state directly.
	Manager *service.Manager

	closers []func()
}

// New assembles the service from configuration: it selects each adapter, builds
// the router and room Manager, and starts the JetStream deletion consumer in
// Alkemio mode. The returned App's Close must be called on shutdown to release
// live rooms (persisting a final snapshot each) and close the durable backends.
// A wiring failure (bad backend config, unreachable database or broker) returns an error and
// leaves nothing started.
func New(ctx context.Context, cfg *config.Config, logger *zap.Logger) (*App, error) {
	deps, depsCleanup, err := buildDeps(ctx, cfg, logger)
	if err != nil {
		return nil, err
	}

	handler, manager := buildRouter(ctx, cfg, deps, logger)

	private := buildMemoHandler(deps, manager)
	httpAdapter.MountWhiteboardEdit(private, manager)
	httpAdapter.MountMemoInitialization(private, manager.OfferMissingPreview, cfg.Limits.MaxDocBytes)
	a := &App{Handler: handler, MemoHandler: private, Manager: manager}
	// Order matters on Close: stop the lifecycle consumer, then release rooms
	// (Manager.Close), then close the durable backends. We append in that reverse
	// order below and Close drains last-in-first-out.
	a.closers = append(a.closers, depsCleanup)
	a.closers = append(a.closers, manager.Close)

	if err := startLifecycle(ctx, cfg, manager, logger, &a.closers); err != nil {
		a.Close()
		return nil, err
	}
	a.startPreviewRecovery(ctx, deps, logger)
	return a, nil
}

func (a *App) startPreviewRecovery(ctx context.Context, deps service.Deps, logger *zap.Logger) {
	metadata, ok := deps.PreviewMetadata.(metapostgres.Store)
	if !ok {
		return
	}
	recovery, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	a.closers = append(a.closers, func() { cancel(); <-done })
	go func() {
		defer close(done)
		for recovery.Err() == nil {
			documents, err := metadata.MissingPreviews(recovery)
			if err != nil {
				if recovery.Err() == nil {
					logger.Error("list missing collaboration previews", logging.ErrorDetails(err))
				}
			} else {
				service.RecoverPreviews(recovery, deps, documents, logger)
				if recovery.Err() == nil {
					logger.Info("collaboration preview recovery completed", zap.Int("candidates", len(documents)))
				}
			}
			timer := time.NewTimer(service.PreviewRecoveryInterval)
			select {
			case <-recovery.Done():
			case <-timer.C:
			}
			timer.Stop()
		}
	}()
}

// buildMemoHandler serves the private reads: a memo's saved Markdown, and a whiteboard's PDF and a memo's HTML from their current
// content.
func buildMemoHandler(deps service.Deps, manager *service.Manager) *chi.Mux {
	router := httpAdapter.NewMemoMarkdownRouter(service.NewMemoMarkdownReader(deps.Metadata, deps.PreviewCheckpoint))
	httpAdapter.MountSavedText(router, "/internal/whiteboards/{id}/search-text", "text/plain; charset=utf-8",
		service.NewWhiteboardTextReader(deps.Metadata, deps.PreviewCheckpoint))
	httpAdapter.MountCurrentReads(router, manager.WhiteboardPDF, manager.MemoHTML)
	return router
}

// Close releases every live room (final snapshot + teardown) and closes the
// durable backends, in reverse wiring order. Idempotent enough for a deferred
// call after a failed New.
func (a *App) Close() {
	for i := len(a.closers) - 1; i >= 0; i-- {
		a.closers[i]()
	}
	a.closers = nil
}

// buildDeps selects a concrete adapter per outbound port from configuration and
// assembles the domain dependency set. It returns a
// cleanup that closes the backends that hold connections (Redis and PostgreSQL)
// on shutdown. The in-process selections (inmemory / inline / open) let the
// service run with nothing else present, which is the tests/local fixture and
// not a deployment; any other selection wires the matching integrated
// adapter, failing fast if its config is incomplete.

func buildDeps(ctx context.Context, cfg *config.Config, logger *zap.Logger) (service.Deps, func(), error) {
	var closers []func()
	cleanup := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}

	fanout, err := buildHub(cfg, logger, &closers)
	if err != nil {
		cleanup()
		return service.Deps{}, nil, err
	}

	metadata, contributor, err := buildMetadata(ctx, cfg, &closers)
	if err != nil {
		cleanup()
		return service.Deps{}, nil, err
	}

	checkpoint, err := buildCheckpoint(cfg, metadata)
	if err != nil {
		cleanup()
		return service.Deps{}, nil, err
	}

	auth := buildAuthN(cfg)
	authz, err := buildAuthZ(cfg, &closers)
	if err != nil {
		cleanup()
		return service.Deps{}, nil, err
	}

	deps := service.Deps{
		Hub:               fanout,
		Metadata:          metadata,
		Checkpoint:        checkpoint,
		Auth:              auth,
		AuthZ:             authz,
		FileOrigin:        cfg.FileOrigin,
		Contributor:       contributor,
		PreviewCheckpoint: checkpoint,
	}
	if core, ok := authz.(*authzeval.Adapter); ok {
		deps.PlaceFiles = core.PlaceFiles
		deps.LiveAccess = core.LiveAccess
	}
	if cfg.CheckpointStore == config.CheckpointStoreFileService {
		bounded := *cfg
		bounded.FileService.MaxUploadSize = int64(cfg.Limits.MaxDocBytes)
		deps.PreviewCheckpoint, err = buildCheckpoint(&bounded, metadata)
		if err != nil {
			cleanup()
			return service.Deps{}, nil, err
		}
	}
	// The durable topology already controls which writer may exist; private
	// artifacts do not require a feature flag or another deployment check.
	if cfg.CheckpointStore == config.CheckpointStoreFileService && cfg.HubMode == config.HubInMemory {
		fileConfig := collaborationFileConfig(cfg, metadata)
		if durable, ok := metadata.(metapostgres.Store); ok {
			deps.PreviewMetadata = durable
		}
		deps.PreviewFiles, err = persistfileservice.NewPreviewFiles(fileConfig)
		if err != nil {
			cleanup()
			return service.Deps{}, nil, err
		}
	}
	return deps, cleanup, nil
}

func buildHub(cfg *config.Config, logger *zap.Logger, closers *[]func()) (hub.Hub, error) {
	if cfg.HubMode != config.HubRedis {
		// The core's shipped single-process hub. Not a no-op: the room publishes and
		// subscribes on this path too, so single-pod exercises the same code multi-pod
		// does rather than a stub.
		return hub.NewInProcess(), nil
	}
	// The instance id distinguishes THIS process on the wire so its own publishes,
	// which Redis loops straight back, are not delivered a second time on top of
	// the synchronous local delivery. Uniqueness is what matters, not stability
	// across restarts.
	h, err := hubredis.New(cfg.Redis.URL, uuid.NewString())
	if err != nil {
		return nil, fmt.Errorf("redis fan-out: %w", err)
	}
	*closers = append(*closers, func() { _ = h.Close() })
	logger.Info("redis fan-out enabled")
	return h, nil
}

func buildMetadata(ctx context.Context, cfg *config.Config, closers *[]func()) (port.MetadataStore, port.Contributor, error) {
	if cfg.MetadataStore != config.MetadataStorePostgres {
		return metainmem.New(), nil, nil
	}
	poolConfig, err := cfg.DB.PoolConfig()
	if err != nil {
		return nil, nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, nil, err
	}
	*closers = append(*closers, pool.Close)
	source := pgscope.New(pool)
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	if err != nil {
		return nil, nil, err
	}
	store := postgres.NewStore(source, coreconfig.CorePolicy{Shared: cfg.Shared})
	store.SetRegistry(registry)
	actor, err := store.ServiceActor(ctx, "core")
	if err != nil {
		return nil, nil, err
	}
	metadata := metapostgres.Store{DB: store, Actor: actor}
	return metadata, metadata, nil
}

func startLifecycle(ctx context.Context, cfg *config.Config, manager *service.Manager, logger *zap.Logger, closers *[]func()) error {
	if cfg.MetadataStore != config.MetadataStorePostgres {
		return nil
	}
	startup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	broker, err := nats.Connect(startup, cfg.NATSURL, logger.Named("nats"))
	if err != nil {
		return err
	}
	*closers = append(*closers, func() {
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := broker.Close(shutdown); err != nil {
			logger.Warn("close NATS", zap.Error(err))
		}
	})
	stop, err := broker.ConsumeKind(ctx, "document.deleted.v1", "", func(ctx context.Context, event nats.Envelope) error {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return manager.CloseDeleted(ctx, model.DocumentID(event.AggregateID.String()))
	})
	if err != nil {
		return fmt.Errorf("document deletion consumer: %w", err)
	}
	*closers = append(*closers, stop)
	if cfg.AuthZMode == config.AuthZModeEval {
		stop, err = broker.ConsumeKind(ctx, nats.AccessChangedKind, "", func(ctx context.Context, event nats.Envelope) error {
			scope, err := event.AccessScope()
			if err != nil {
				return err
			}
			return manager.Reauthorize(ctx, scope)
		})
		if err != nil {
			return fmt.Errorf("access change consumer: %w", err)
		}
		*closers = append(*closers, stop)
	}
	return nil
}

// buildCheckpoint selects the persistence adapter.
//
// It returns a plain CheckpointStore. The deletion capability was required here
// only so the owner-delete cascade could erase a snapshot; `server` owns that
// cascade, so nothing in this service deletes one and nothing needs to assert it
// can.
//
// Only two shapes exist. file-service is the deployed one; `inline` resolves to
// the in-process store, which backs the test suite, the local development loop
// and the zero-dependency smoke test. Any other value is rejected by
// config.Load and cannot reach here.
func buildCheckpoint(cfg *config.Config, metadata port.MetadataStore) (persistence.CheckpointStore, error) {
	if cfg.CheckpointStore == config.CheckpointStoreFileService {
		return persistfileservice.New(collaborationFileConfig(cfg, metadata), metapointer.New(metadata))
	}
	store := persistinprocess.New()
	store.MaxReadBytes = cfg.Limits.MaxDocBytes
	return store, nil
}

func collaborationFileConfig(cfg *config.Config, metadata port.MetadataStore) persistfileservice.Config {
	files := persistfileservice.Config{BaseURL: cfg.FileService.BaseURL, MaxUploadSize: cfg.FileService.MaxUploadSize}
	if durable, ok := metadata.(metapostgres.Store); ok {
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		files.Actor = durable.Actor
		files.CheckInitialReferences = func(ctx context.Context, id backend.DocumentID, data []byte) error {
			document, err := uuid.Parse(string(id))
			if err != nil {
				return err
			}
			owned, err := durable.FileIDs(ctx, document)
			if err != nil {
				return err
			}
			return fileref.ValidateSnapshot(data, "", cfg.FileOrigin, owned)
		}
		files.HTTPClient = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Protocols: protocols},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return files
}

// buildAuthN selects the handshake-AuthN adapter from cfg.AuthMode, independently
// of AuthZ.
//
// Two adapters: `header` trusts a gateway-stamped actor id (the Alkemio topology,
// where Traefik forward-auth calls server and server stamps the header), and
// `open` authenticates everyone anonymously for the in-process development and
// test path. There is no third: direct credential validation in this service
// duplicated identity resolution that the gateway already performs.
func buildAuthN(cfg *config.Config) port.Auth {
	if cfg.AuthMode == config.AuthModeHeader {
		return authheader.New()
	}
	return authopen.New()
}

func buildAuthZ(cfg *config.Config, closers *[]func()) (port.AuthZ, error) {
	if cfg.AuthZMode != config.AuthZModeEval {
		return authopen.New(), nil
	}
	core, err := corehttp.NewFileCoreClient(cfg.AuthZEval.ServiceURL, 30*time.Second)
	if err != nil {
		return nil, err
	}
	*closers = append(*closers, core.Close)
	c := cfg.AuthZEval
	return authzeval.New(core, c.BreakerFailureThreshold, time.Duration(c.BreakerTimeoutSeconds)*time.Second, uint32(c.BreakerHalfOpenMaxReqs)), nil //nolint:gosec // validated positive configuration
}

func buildRouter(ctx context.Context, cfg *config.Config, deps service.Deps, logger *zap.Logger) (http.Handler, *service.Manager) {
	httpAdapter.InitMetrics()

	roomCfg := service.DefaultRoomConfig()
	roomCfg.Limits = service.Limits{
		MaxDocBytes:      cfg.Limits.MaxDocBytes,
		MaxConnsPerRoom:  cfg.Limits.MaxConnsPerRoom,
		UpdateRatePerSec: cfg.Limits.UpdateRatePerSec,
		UpdateBurst:      cfg.Limits.UpdateBurst,
		// 0 means "use the core default" rather than "escalate on the first failed
		// flush", which a literal 0 threshold would mean — a single transient blip
		// would then tear down a healthy room and discard its edits.
		FlushFailureThreshold: cfg.Limits.FlushFailureThreshold,
	}
	roomCfg.ContributionWindow = time.Duration(cfg.Limits.ContributionWindowSeconds) * time.Second
	roomCfg.IdleTimeout = time.Duration(cfg.Limits.IdleReleaseSeconds) * time.Second
	// Apply unconditionally: 0 is a meaningful value (disables periodic saves —
	// persist only on idle-release/close), so guarding on >0 would make
	// SAVE_DEBOUNCE_MILLIS=0 silently fall back to the 2000ms default.
	roomCfg.SaveDebounce = time.Duration(cfg.Limits.SaveDebounceMillis) * time.Millisecond
	manager := service.NewManager(ctx, deps, roomCfg, httpAdapter.PrometheusMetrics{}, logger.Named("rooms"))

	collab := &ws.Handler{
		Auth:    deps.Auth,
		Manager: manager,
		Logger:  logger.Named("ws"),
		// The `header` AuthN adapter reads the gateway-stamped actor id from this
		// header. The Alkemio deployment terminates auth at the gateway and forwards
		// the resolved actor id (AUTH_TOKEN_HEADER=X-Alkemio-Actor-Id). There is no
		// default name; `open` mode leaves it empty and ignores the credential.
		ActorIDHeader: cfg.Auth.ActorIDHeader,
		// A single inbound WS message must accommodate a full-doc SyncStep2 (the v2
		// snapshot, up to MaxDocBytes) plus framing; the 32 KiB coder/websocket
		// default would close the socket on any real document and loop the client.
		ReadLimitBytes: ws.ReadLimitFor(cfg.Limits.MaxDocBytes),
	}

	routerDeps := httpAdapter.Deps{
		CollabHandler: collab,
		Logger:        logger,
	}
	if cfg.MetadataStore != config.MetadataStorePostgres {
		routerDeps.CollabAPI = &httpAdapter.CollabAPIHandler{Lifecycle: manager}
	}

	router := httpAdapter.NewRouter(routerDeps)
	return router, manager
}
