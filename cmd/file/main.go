// Command file is the file container: GET /api/files/{id} through core's file verdict, the browser upload
// PUT /api/storage/{bucket}/files with a core-signed upload token and, on the internal h2c listener, the
// private file-service routes, over the storage targets of the shared ledger.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"go.uber.org/zap/exp/zapslog"

	"github.com/alkem-io/server-go/cmd/file/trust-gateway/alkemio"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/wopi"
	"github.com/alkem-io/server-go/internal/adapter/collab"
	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/imaging"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/logging"
)

func main() { os.Exit(realMain(context.Background(), os.Args[1:]...)) }

func realMain(parent context.Context, args ...string) int {
	logging.DiscardStandardLogs()
	ctx, cancel := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var sweepDims bool
	switch {
	case len(args) == 0, len(args) == 1 && args[0] == "serve":
	case len(args) == 1 && args[0] == "sweep-dims":
		sweepDims = true
	default:
		logging.New(os.Stdout, "file", logging.Settings{}).Error("invalid file command, expected serve or sweep-dims")
		return 1
	}
	if err := runFileMode(ctx, nil, sweepDims); err != nil {
		return 1
	}
	return 0
}

func run(ctx context.Context, logger *zap.Logger) error {
	return runFileMode(ctx, logger, false)
}

//nolint:gocyclo // startup opens each dependency in order and returns its own error
func runFileMode(ctx context.Context, logger *zap.Logger, sweepDims bool) (err error) {
	cfg, err := config.LoadFile()
	if logger == nil {
		logger = logging.New(os.Stdout, "file", cfg.Logging)
		restoreLogger := zap.ReplaceGlobals(logger)
		defer restoreLogger()
		cfg.Unknown.Log(logger)
		defer func() {
			if err != nil {
				logger.Error("file server exited with error", logging.ErrorDetails(err))
			}
			_ = logger.Sync()
		}()
	}
	if err != nil {
		return logging.Diagnostic("file configuration").Wrap(err)
	}
	stopTracing, err := config.StartTracing(ctx, "file", logger)
	if err != nil {
		return logging.Diagnostic("tracing").Wrap(err)
	}
	defer stopTracing()
	poolConfig, err := cfg.DB.PoolConfig()
	if err != nil {
		return logging.Diagnostic("database configuration").Wrap(err)
	}
	poolConfig.ConnConfig.Tracer = postgres.QueryTracer(false)
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return logging.Diagnostic("database").Wrap(err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return logging.Diagnostic("database").Wrap(err)
	}
	source := pgscope.New(pool)
	// The file process compiles declarations. Core validates its own consumer handlers.
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	if err != nil {
		return logging.Diagnostic("registry").Wrap(err)
	}
	store := postgres.NewStore(source, config.CorePolicy{Shared: cfg.Shared})
	store.SetRegistry(registry)
	actor, err := store.ServiceActor(ctx, "core")
	if err != nil {
		return logging.Diagnostic("system actor").Wrap(err)
	}
	ctx = app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})

	staging, reaper, err := storage.OpenStages(ctx, filepath.Join(cfg.CacheDirectory, "stage"))
	if err != nil {
		return logging.Diagnostic("upload staging").Wrap(err)
	}
	metrics := &app.FileMetrics{}
	targets, err := storageTargets(ctx, store, staging, metrics)
	if err != nil {
		return err
	}
	cache, err := storage.NewCache(ctx, filepath.Join(cfg.CacheDirectory, "cache"), cfg.CacheBytes, app.FileCachePolicy{MaxResidence: cfg.CacheMaxResidence, ReconcileInterval: cfg.Shared.FileCache.ReconcileInterval}, store)
	if err != nil {
		return logging.Diagnostic("file cache").Wrap(err)
	}
	core, err := httpadapter.NewFileCoreClient(cfg.CoreInternalURL)
	if err != nil {
		return logging.Diagnostic("core client").Wrap(err)
	}
	defer core.Close()
	verdicts, err := fileverdict.NewCoreVerdictClient(core)
	if err != nil {
		return logging.Diagnostic("core client").Wrap(err)
	}
	download := &app.FileDownloadService{Verdicts: verdicts, Repository: store, Cache: cache, Targets: targets, System: actor, Metrics: metrics}
	upload, err := uploads(ctx, cfg, store, staging, targets, registry.FileProcessing, logger)
	if err != nil {
		return err
	}
	if processor, ok := upload.ingest.Images.(interface {
		Downscale(context.Context, io.Reader, io.Writer, string, app.ImageLevel) (bool, error)
	}); ok {
		download.Variant = func(ctx context.Context, level, mime string, blob app.Blob, sources []app.BlobStorage) (app.BlobReader, bool, error) {
			return cache.OpenVariant(ctx, level, blob, sources, func(ctx context.Context, source io.Reader, dest io.Writer, size app.ImageLevel) (bool, error) {
				return processor.Downscale(ctx, source, dest, mime, size)
			})
		}
	}
	upload.ingest.Metrics = metrics
	repairs := &app.FileRepairs{Repository: store, Files: download, Images: upload.ingest.Images, Logger: logger, Metrics: metrics}
	if sweepDims {
		return repairs.Run(ctx, true)
	}
	if err := repairs.Run(ctx, false); err != nil && ctx.Err() == nil {
		logger.Error("file MIME repair ended before the scan completed", zap.Error(err))
	}
	if err := reapStages(ctx, reaper, registry.FileStagingGrace, registry.FileProcessing.StageCleanup, cfg.Shared.FileCache.ReconcileInterval, logger); err != nil {
		return logging.Diagnostic("stage cleanup").Wrap(err)
	}
	go reconcileCache(ctx, actor, cache, cfg.Shared.FileCache.ReconcileInterval, logger)
	replication := app.NewFileReplicationService(store, staging, targets, logger)
	replicaMetrics := newFileReplicaMetrics()
	replication.Observe = replicaMetrics.observe
	replicaCtx, stopReplication := context.WithCancel(ctx)
	replicationDone := make(chan struct{})
	defer func() {
		stopReplication()
		<-replicationDone
	}()
	go func(ctx context.Context) {
		defer close(replicationDone)
		app.TickLoop(ctx, cfg.ReplicaInterval, 0, func(ctx context.Context) error {
			return replicateDue(ctx, replication, replicaPage)
		}, func(cause any, panicked bool) {
			logger.Error("replication pass failed", zap.Any("cause", cause), zap.Bool("panic", panicked))
		})
	}(replicaCtx)

	deletes, renames := &app.FileDeleteService{Repository: store}, &app.FileRenameService{Repository: store, Documents: store}
	documents := wopiDocuments(ctx, cfg, wopi.Deps{Pool: pool, Download: download, Ingest: upload.ingest, Renames: renames,
		Events: &app.DocumentEventService{Transactor: store, Documents: store}, Documents: store, Previews: store, System: actor, Logger: logger})
	if documents != nil {
		consuming, stopConsuming := context.WithCancel(ctx)
		consumerDone := make(chan struct{})
		defer func() { stopConsuming(); <-consumerDone }()
		go func() {
			defer close(consumerDone)
			serveAccessChanges(consuming, cfg.NATSURL, logger, func(ctx context.Context, scope domain.AccessScope) error {
				return store.RecheckWOPITokens(ctx, scope, core.LiveAccess)
			})
		}()
		upload.preview = documents.SchedulePreview
		recovery, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		defer func() { cancel(); <-done }()
		go func() {
			defer close(done)
			if err := repairs.RunOfficePreviews(recovery, store.MissingOfficePreviews, documents.RepairPreview); err != nil && recovery.Err() == nil {
				logger.Error("Office preview repair ended before the scan completed", zap.Error(err))
			}
		}()
	}
	// The imported trust gateway: absent settings or an untagged build mean no signer.
	signer, err := alkemio.Mount(cfg.Trust, &alkemio.Store{Context: app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor}),
		Rows: store, Stage: upload.ingest.StageTrustedFile}, slog.New(zapslog.NewHandler(logger.Core())))
	if err != nil {
		return logging.Diagnostic("trust gateway").Wrap(err)
	}
	internal := chi.NewRouter()
	serveChain(internal, logger, true)
	internalRoutes(internal, documents)
	imaging, _ := upload.ingest.Images.(memoImaging) // libvips in the vips build; none otherwise
	pdfs := documentPDFs(cfg, store, download, documents, imaging, logger)
	files := &legacyHandler{fileOrigin: cfg.PublicFileOrigin, store: store, ingest: upload.ingest, stall: cfg.UploadStallTimeout, deletes: deletes,
		download: download, system: actor, logger: logger, metrics: metrics}
	legacyRoutes(internal, files)
	signatureRoutes(internal, files, pdfs, signer)
	observeFileRoutes(internal, app.ActorFrom(ctx), targets, replication.Circuit, store, metrics, replicaMetrics, logger)
	public := router(pool, targets, download, upload, documents, logger)
	documentDownloadRoute(public, pdfs)
	if signer != nil {
		public.Method(http.MethodGet, alkemio.CallbackPath, signer)
	}
	return serveFileHTTP(ctx, cfg, logger, public, internal, core, download, upload)
}

func serveFileHTTP(ctx context.Context, cfg config.File, logger *zap.Logger, public, internal chi.Router,
	core app.MatrixFileCore, download *app.FileDownloadService, upload *uploadHandler,
) error {
	thumbnails, _ := upload.ingest.Images.(app.ImageThumbnailer)
	if err := httpadapter.MatrixMediaRoutes(public, httpadapter.MatrixMediaDeps{
		Download: download, Core: core, Ingest: upload.ingest, UploadVerifier: upload.verifier,
		Boundary: matrixclient.BearerBoundary(),
		UploadBody: func(w http.ResponseWriter, body io.ReadCloser, limit int64) io.ReadCloser {
			return newProgressReader(w, body, limit, upload.stall)
		},
		Logger: logger, Thumbnails: thumbnails,
	}); err != nil {
		return logging.Diagnostic("media routes").Wrap(err)
	}
	if err := serveAll(ctx, logger, newHTTPServer(fmt.Sprintf(":%d", cfg.Port), public), newHTTPServer(cfg.InternalAddress, internal)); err != nil {
		return logging.Diagnostic("listeners").Wrap(err)
	}
	return nil
}

// uploads composes the browser upload: core's upload token verified locally, bytes staged on the cache volume, images
// normalized by libvips. The file image is the vips build; a build without it stores images as received and unmeasured, as
// file-service's stub build did.
func uploads(ctx context.Context, cfg config.File, store *postgres.Store, staging *storage.Local, targets map[string]app.BlobStorage, processing app.FileProcessing, logger *zap.Logger) (*uploadHandler, error) {
	verifier, err := httpadapter.NewUploadTokenVerifier(cfg.UploadPublicKeys)
	if err != nil {
		return nil, logging.Diagnostic("upload token verifier").Wrap(err)
	}
	processor, err := imaging.New(ctx, logger, cfg.Imaging)
	var images app.ImageProcessor
	switch {
	case errors.Is(err, app.ErrImagingUnavailable):
		logger.Warn("file imaging unavailable: uploaded images are stored as received")
	case err != nil:
		return nil, logging.Diagnostic("image processing").Wrap(err)
	default:
		images = processor
	}
	ingest := &app.FileIngestService{Publisher: store, Buckets: store, Contents: store, Staging: staging, Targets: targets, Images: images, Processing: processing}
	return &uploadHandler{ingest: ingest, verifier: verifier, stall: cfg.UploadStallTimeout, logger: logger}, nil
}

type targetLister interface {
	FileStorageTargets(context.Context) ([]app.FileStorageTarget, error)
}

// storageTargets opens one adapter per enabled storage_target row and proves it writable; every target is a replica the
// reader may use.
func storageTargets(ctx context.Context, store targetLister, staging *storage.Local, metrics *app.FileMetrics) (map[string]app.BlobStorage, error) {
	rows, err := store.FileStorageTargets(ctx)
	if err != nil {
		return nil, logging.Diagnostic("storage targets").Wrap(err)
	}
	credentials, err := config.LoadFileStorageCredentials()
	if err != nil {
		return nil, logging.Diagnostic("storage credentials").Wrap(err)
	}
	targets := make(map[string]app.BlobStorage, len(rows))
	for _, target := range rows {
		adapter, err := openTarget(ctx, target, credentials, staging)
		if err == nil {
			err = adapter.WriteProbe(ctx)
		}
		if reason := logging.Diagnostic(""); errors.As(err, &reason) {
			return nil, err // an authored reason already names the target
		}
		if err != nil {
			return nil, logging.Diagnostic("storage target " + target.Name).Wrap(err)
		}
		targets[target.Name] = observedStorage{probedStorage: adapter, metrics: metrics}
	}
	if len(targets) == 0 {
		return nil, logging.Diagnostic("no enabled storage target")
	}
	return targets, nil
}

// targetKind owns one storage_target.kind's validation and construction (file-replication-service e1f7f37
// config.targetFactories): an unknown kind or a missing field fails start-up naming the target and its kind, and a new kind is
// one entry. It lives with the composition root because the adapters it builds are not config's to import.
type targetKind func(context.Context, app.FileStorageTarget, map[string]config.FileStorageCredential, *storage.Local) (probedStorage, error)

var targetKinds = map[string]targetKind{"fs": openFilesystemTarget, "s3": openS3Target}

func openTarget(ctx context.Context, target app.FileStorageTarget, credentials map[string]config.FileStorageCredential, staging *storage.Local) (probedStorage, error) {
	open, ok := targetKinds[target.Kind]
	if !ok {
		return nil, logging.Diagnostic("storage target " + target.Name + " has an unknown kind (want fs|s3)")
	}
	return open(ctx, target, credentials, staging)
}

func openFilesystemTarget(ctx context.Context, target app.FileStorageTarget, _ map[string]config.FileStorageCredential, _ *storage.Local) (probedStorage, error) {
	if !filepath.IsAbs(target.Endpoint) {
		return nil, logging.Diagnostic("storage target " + target.Name + " (fs) needs an absolute filesystem endpoint")
	}
	return storage.OpenLocal(ctx, target.Endpoint)
}

func openS3Target(ctx context.Context, target app.FileStorageTarget, credentials map[string]config.FileStorageCredential, staging *storage.Local) (probedStorage, error) {
	if target.Endpoint == "" || target.Bucket == "" {
		return nil, logging.Diagnostic("storage target " + target.Name + " (s3) requires endpoint and bucket")
	}
	credential, ok := credentials[target.Name]
	if !ok {
		return nil, logging.Diagnostic("storage target " + target.Name + " (s3) missing FILE_STORAGE_CREDENTIALS entry")
	}
	// static credentials sign every request; an empty key or region fails every put, so it fails start-up instead
	if credential.AccessKey == "" || credential.SecretKey == "" || credential.Region == "" {
		return nil, logging.Diagnostic("storage target " + target.Name + " (s3) credentials require access_key, secret_key and region")
	}
	return storage.NewS3(ctx, target.Endpoint, target.Bucket, credential, staging)
}

// probedStorage is a target adapter that proves at start-up it can write, so an unwritable enabled target refuses the
// container instead of failing every replica.
type probedStorage interface {
	app.BlobStorage
	reachable
	WriteProbe(context.Context) error
}

type pinger interface{ Ping(context.Context) error }

type reachable interface{ Reachable(context.Context) error }

// router serves liveness, readiness (the database and every enabled storage target reachable, fail closed), downloads and
// browser uploads.
func router(pool pinger, targets map[string]app.BlobStorage, download *app.FileDownloadService, upload *uploadHandler, documents *wopi.Service, logger *zap.Logger) chi.Router {
	r := chi.NewRouter()
	serveChain(r, logger, false)
	r.Get("/live", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		if err := ready(r.Context(), pool, targets); err != nil {
			logger.Warn("file server not ready", zap.Error(err))
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	httpadapter.FileDownloadRoutes(r, download, logger)
	uploadRoutes(r, upload)
	if documents != nil {
		// The moved WOPI service routes its own full paths with a fresh routing context.
		fresh := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			documents.Router.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, nil)))
		})
		r.Handle("/wopi/*", fresh)
	}
	return r
}

// documentPDFs composes the PDF paths: Collabora through the moved WOPI service, a whiteboard through collab's private listener;
// either unset answers UNAVAILABLE for its kinds.
func documentPDFs(cfg config.File, store *postgres.Store, download *app.FileDownloadService, documents *wopi.Service, imaging memoImaging,
	logger *zap.Logger) *app.DocumentPDFService {
	pdfs := &app.DocumentPDFService{Repository: store, Files: download, Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: logger}}
	if documents != nil {
		pdfs.Office = documents.OfficePDF
	}
	if cfg.CollabInternalURL != "" {
		editor := collab.NewWhiteboardEditor(cfg.CollabInternalURL)
		pdfs.Whiteboard = editor.WhiteboardPDF
		pdfs.Memo = func(ctx context.Context, id uuid.UUID) (io.ReadCloser, error) { // collab's HTML, the memo's own files, legacy's page
			body, err := editor.MemoHTML(ctx, id)
			if err != nil {
				return nil, err
			}
			owned, err := store.CollaborationFileIDs(ctx, id)
			if err != nil {
				return nil, err
			}
			page, images, err := memoPage(ctx, body, owned, download.OpenInternalFile, imaging, cfg.PublicFileOrigin)
			if err != nil {
				return nil, err
			}
			pdf, err := memoPDF(ctx, page, images)
			return io.NopCloser(bytes.NewReader(pdf)), err
		}
	}
	return pdfs
}

// wopiDocuments starts the WOPI service moved into the file container when WOPI_COLLABORA_URL configures it, nil when
// it is not configured.
func wopiDocuments(ctx context.Context, cfg config.File, deps wopi.Deps) *wopi.Service {
	if cfg.WOPI.CollaboraURL == "" {
		return nil
	}
	deps.Config, deps.CoreInternalURL = cfg.WOPI, cfg.CoreInternalURL
	moved := wopi.New(deps)
	moved.Start(ctx)
	return moved
}

func ready(ctx context.Context, pool pinger, targets map[string]app.BlobStorage) error {
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("database: %w", err)
	}
	for name, target := range targets {
		probe, ok := target.(reachable)
		if !ok {
			return fmt.Errorf("storage target %s has no reachability probe", name)
		}
		if err := probe.Reachable(ctx); err != nil {
			return fmt.Errorf("storage target %s: %w", name, err)
		}
	}
	return nil
}

// replicaPage is the ledger rows one claim reads, the ledger's page size elsewhere (file.sql, file_staging.sql). A pass
// claims pages until one makes no replica present, so the page bounds no work.
const replicaPage = 1000

// replicateDue is one replication pass: it claims page after page of due rows, each row's failure kept, until a page makes
// no replica present or the pass's context ends. A row that fails again is claimed after the rows not yet tried, so a page
// of only failing rows makes nothing present and ends the pass.
func replicateDue(ctx context.Context, replication *app.FileReplicationService, page int32) error {
	var failures []error
	for ctx.Err() == nil {
		copied, err := replication.Replicate(ctx, page)
		failures = append(failures, err)
		if copied == 0 {
			break
		}
	}
	return errors.Join(failures...)
}

// stageCleanupAfterGrace is the platform.options.file_processing.stage_cleanup value that runs the crash-stage reaper (the
// seeded value); "disabled" runs none, and any other value stops the container.
const stageCleanupAfterGrace = "after_grace"

type stageReaper interface {
	Reap(context.Context, time.Duration) (int, error)
}

// reapStages starts the crash-stage reaper on the cache-reconcile tick when the declaration enables it: stages a crashed
// process left in the owned staging directory are removed once older than the platform's staging grace.
func reapStages(ctx context.Context, reaper stageReaper, grace time.Duration, cleanup string, interval time.Duration, logger *zap.Logger) error {
	switch cleanup {
	case "disabled":
		return nil
	case stageCleanupAfterGrace:
	default:
		return fmt.Errorf("unknown file_processing.stage_cleanup declaration %q", cleanup)
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			if removed, err := reaper.Reap(ctx, grace); err != nil && ctx.Err() == nil {
				logger.Error("crash-stage reaping failed", zap.Error(err))
			} else if removed > 0 {
				logger.Info("crash stages removed", zap.Int("stages", removed))
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return nil
}

type reconciler interface{ Reconcile(context.Context) error }

func reconcileCache(ctx context.Context, actor uuid.UUID, cache reconciler, interval time.Duration, logger *zap.Logger) {
	ctx = app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := cache.Reconcile(ctx); err != nil && ctx.Err() == nil {
				logger.Error("file cache reconciliation failed", zap.Error(err))
			}
		}
	}
}

// serveAll runs the public and the internal listener until ctx ends; either one failing stops both.
func serveAll(ctx context.Context, logger *zap.Logger, servers ...*http.Server) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan error, len(servers))
	for _, server := range servers {
		go func() { results <- serve(ctx, server, logger) }()
	}
	var first error
	for range servers {
		if err := <-results; err != nil && first == nil {
			first = err
			cancel()
		}
	}
	return first
}

func serve(ctx context.Context, server *http.Server, logger *zap.Logger) error {
	result := make(chan error, 1)
	go func() {
		logger.Info("file server listening", zap.String("address", server.Addr))
		result <- server.ListenAndServe()
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		// Requests drain until they end; the orchestrator's kill at the pod's grace period is the bound.
		return server.Shutdown(context.WithoutCancel(ctx))
	}
}
