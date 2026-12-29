package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/99designs/gqlgen/graphql/playground"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	collabadapter "github.com/alkem-io/server-go/internal/adapter/collab"
	gqladapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/hydra"
	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/devtoken"
	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/secretbox"
	"github.com/alkem-io/server-go/internal/session"
)

func main() {
	os.Exit(realMain(context.Background()))
}

func warnOnCloseError(logger *zap.Logger, message string, err error) {
	if err != nil {
		logger.Warn(message, zap.Error(err))
	}
}

// identityInfra loads the session policy and connects Redis for the BFF.
func identityInfra(ctx context.Context, cfg *config.Config, lookups *postgres.IdentityLookups, logger *zap.Logger) (*goredis.Client, *middleware.SessionConfig, error) {
	policy, err := lookups.SessionPolicy(ctx)
	if err != nil {
		return nil, nil, logging.Diagnostic("session policy").Wrap(err)
	}
	rdb := goredis.NewClient(&goredis.Options{
		Addr: fmt.Sprintf("%s:%d", cfg.Identity.Redis.Host, cfg.Identity.Redis.Port),
	})
	if err := rdb.Ping(ctx).Err(); err != nil {
		return nil, nil, errors.Join(logging.Diagnostic("redis ping").Wrap(err), rdb.Close())
	}
	logger.Info("redis connected",
		zap.String("host", cfg.Identity.Redis.Host), zap.Int("port", cfg.Identity.Redis.Port))
	idleTTL := time.Duration(cfg.Identity.Session.IdleTTLS) * time.Second
	return rdb, &middleware.SessionConfig{
		Store:                   redisadapter.NewStore(rdb, idleTTL, policy.GuestIdleTTL),
		CookieName:              cfg.Identity.Session.CookieName,
		CookieDomain:            cfg.Identity.Session.CookieDomain,
		CookieSecure:            cfg.Identity.Session.CookieSecure,
		Key:                     devtoken.DecodeKey(cfg.Identity.Session.SigningKey),
		IdleTTL:                 idleTTL,
		AbsoluteTTL:             time.Duration(cfg.Identity.Session.AbsoluteTTLS) * time.Second,
		GuestIdleTTL:            policy.GuestIdleTTL,
		GuestAbsoluteTTL:        policy.GuestAbsoluteTTL,
		PrivilegedSessionMaxAge: policy.Freshness,
	}, nil
}

type identityRuntime struct {
	provider *app.OIDCProvider
	kratos   *kratos.Client
	actor    app.ActorResolver
	store    *postgres.Store
}

func buildIdentityRuntime(ctx context.Context, cfg *config.Config, store *postgres.Store, lookups *postgres.IdentityLookups,
	logger *zap.Logger) (*identityRuntime, error) {
	kc := kratos.NewClient(cfg.Identity.KratosAdminURL, cfg.Identity.KratosPublicURL, cfg.Policy.Identity.OIDCProviders...)
	identitySvc := app.NewLinkedIdentityService(lookups)
	oidcProvider := &app.OIDCProvider{
		Hydra: hydra.NewClient(cfg.Identity.HydraAdminURL, cfg.Identity.OIDC.IssuerURL), Sessions: kc, Identities: kc, Identity: identitySvc,
		Admission:      store,
		Clients:        store.OIDCClients(cfg.Identity.OIDCPlaceholders),
		Devices:        store.DeviceGrants(),
		KratosLoginURL: strings.TrimRight(cfg.Public.KratosPublicBaseURL, "/") + "/self-service/login/browser",
		LoginURL:       strings.TrimRight(cfg.Identity.PublicBaseURL, "/") + "/api/oidc/login",
		RegisterURL:    strings.TrimRight(cfg.Identity.PublicBaseURL, "/") + "/api/oidc/register",
		Issuer:         cfg.Identity.OIDC.IssuerURL,
		Logger:         logger,
	}
	if err := oidcProvider.EnsureProvisioned(ctx); err != nil {
		return nil, logging.Diagnostic("oidc clients").Wrap(err)
	}
	if err := oidcProvider.VerifyBrowserClient(ctx, cfg.Identity.OIDC.ClientID); err != nil {
		return nil, logging.Diagnostic("oidc clients").Wrap(err)
	}
	return &identityRuntime{provider: oidcProvider, kratos: kc, actor: app.ActorResolver{Actors: store}, store: store}, nil
}

func mountIdentity(ctx context.Context, r chi.Router, cfg *config.Config, identity *identityRuntime,
	sessionCfg *middleware.SessionConfig, rdb *goredis.Client, offers *app.OfferService, logger *zap.Logger) error {
	if err := httpadapter.Routes(ctx, r, httpadapter.Deps{
		Session:                 sessionCfg,
		OIDC:                    cfg.Identity.OIDC,
		PreAuthKey:              cfg.Identity.Session.PreAuthSigningKey,
		AbsoluteTTL:             time.Duration(cfg.Identity.Session.AbsoluteTTLS) * time.Second,
		OIDCProvider:            identity.provider,
		Offers:                  offers,
		Matrix:                  cfg.Matrix,
		Logger:                  logger,
		AppHandoffs:             redisadapter.NewAppHandoffStore(rdb),
		PublicOrigin:            cfg.Identity.PublicBaseURL,
		KratosSessionCookieName: cfg.Identity.KratosSessionCookieName,
		SecondFactorWays:        identity.kratos.SecondFactorWays,
		SecondFactorStatus:      identity.actor.SecondFactorRequirement,
		MatrixDeviceDirectory:   identity.store,
		MatrixBrowserActor:      identity.actor.Resolve,
	}); err != nil {
		return logging.Diagnostic("identity routes").Wrap(err)
	}
	login := http.NotFoundHandler()
	if cfg.NonInteractive.Enabled && !cfg.Server.Production {
		login = httpadapter.NonInteractiveLogin(cfg.NonInteractive, identity.kratos.NativePasswordLogin,
			identity.provider.Identity.Linked, logger)
	}
	r.Method(http.MethodPost, "/api/auth/non-interactive-login", login)
	return nil
}

// routerDeps carries everything buildRouter mounts.
type routerDeps struct {
	cfg          *config.Config
	pool         *pgxpool.Pool
	rdb          *goredis.Client
	sessionCfg   *middleware.SessionConfig
	private      http.Handler
	auth         middleware.AuthConfig
	ics          http.Handler
	kratosLogin  http.Handler
	offers       http.Handler
	mcp          http.Handler
	offerService *app.OfferService
	logger       *zap.Logger
	identity     *identityRuntime
	matrix       func(chi.Router)
}

func buildRouter(ctx context.Context, d routerDeps) (chi.Router, error) {
	r := chi.NewRouter()
	r.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unsupported_endpoint", http.StatusNotImplemented)
	})
	r.Use(func(next http.Handler) http.Handler { return middleware.RequestID(d.logger, next) })
	// The one place the client address is derived: everything below reads it from the request context.
	r.Use(middleware.NewClientIP(d.cfg.Proxy).Middleware)
	// Internal routes are served only on the internal listener; the public mux answers 404 for them.
	r.HandleFunc("/internal/*", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "not_found", http.StatusNotFound) })
	boundary := entryCORS(d.cfg.Identity)
	const privateGraphQL = "/api/private/graphql"
	r.With(boundary).Handle(privateGraphQL, d.private)
	graphiql := playground.Handler("Alkemio GraphiQL", privateGraphQL)
	r.With(boundary).Method(http.MethodGet, "/api/private/graphiql", middleware.Auth(d.auth, d.logger, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !app.ActorFrom(req.Context()).Authentication.Authenticated {
			http.Error(w, "Sign in to use GraphiQL.", http.StatusUnauthorized)
			return
		}
		graphiql(w, req)
	})))
	// The stripped public mount must never become the private GraphQL surface.
	r.With(boundary).Handle("/graphql", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Forwarded-Prefix") == "/api/public" {
			http.Error(w, "unsupported_endpoint", http.StatusNotImplemented)
			return
		}
		d.private.ServeHTTP(w, req)
	}))
	if err := mountIdentity(ctx, r.With(boundary), d.cfg, d.identity, d.sessionCfg, d.rdb, d.offerService, d.logger); err != nil {
		return nil, err
	}
	if d.cfg.Identity.HydraPublicInternalURL != "" {
		var matrixProvider *app.OIDCProvider
		if d.cfg.Matrix.ServerName != "" {
			matrixProvider = d.identity.provider
		}
		if err := httpadapter.MountIssuerRevocation(r, d.cfg.Identity.HydraPublicInternalURL,
			d.cfg.Identity.OIDC.IssuerURL, matrixclient.BearerBoundary(), matrixProvider, d.identity.store, d.logger); err != nil {
			return nil, logging.Diagnostic("mount issuer revocation").Wrap(err)
		}
	}
	if d.kratosLogin != nil {
		r.With(boundary).Method(http.MethodPost, kratosLoginFlowPath, d.kratosLogin)
	}
	if d.offers != nil {
		r.With(boundary).Method(http.MethodPost, httpadapter.OfferExchangeRoute, d.offers)
	}
	if d.mcp != nil {
		r.Handle(httpadapter.MCPRoute, d.mcp)
	}
	if d.ics != nil {
		r.Method(http.MethodGet, httpadapter.CalendarICSRoute, d.ics)
	}
	if d.matrix != nil {
		d.matrix(r)
	}
	r.Get("/healthz", func(w http.ResponseWriter, req *http.Request) {
		// Core checks the database when it starts and exits if that fails, so readiness only asks Redis.
		if err := d.rdb.Ping(req.Context()).Err(); err != nil {
			http.Error(w, "redis unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	return r, nil
}

func mountMCP(ctx context.Context, cfg *config.Config, auth middleware.AuthConfig, store *postgres.Store, services *app.Services,
	logger *zap.Logger, readConfig func(context.Context) (*app.ConfigDocument, error)) (http.Handler, error) {
	publicConfig, err := readConfig(ctx)
	if err != nil {
		return nil, logging.Diagnostic("read MCP configuration").Annotate(err)
	}
	mac := hmac.New(sha256.New, devtoken.DecodeKey(cfg.Identity.Session.SigningKey))
	_, _ = mac.Write([]byte("alkemio/mcp/continuation/v1"))
	cursorKey, err := secretbox.NewKey(app.MCPCursorKeyVersion, mac.Sum(nil))
	if err != nil {
		return nil, logging.Diagnostic("initialize MCP continuation signing").Annotate(err)
	}
	editor := collabadapter.NewWhiteboardEditor(cfg.DocumentOpen.CollabEditURL)
	edit := app.WhiteboardEditService{
		Delegation: store,
		Guard:      &app.AuthzGuard{Access: store.Credentials(), Logger: logger},
		Editor:     editor,
		Documents:  services.Document,
	}
	resources := app.MCPResourceService{CursorKey: cursorKey, Boot: services.Boot, Posts: services.Post, Viewer: services.Viewer,
		Audit: services.AuditRead, WriteAudit: store.Audit(), Search: services.Search,
		Comments: &app.NativeCommentsService{Repository: store}, Boards: store, Contributions: store, Communities: store, Templates: store, Scenes: editor, PublicOrigin: cfg.Identity.PublicBaseURL}
	resources.ActivityKinds = make([]string, len(publicConfig.ActivityKinds))
	for i, kind := range publicConfig.ActivityKinds {
		resources.ActivityKinds[i] = kind.Type
	}
	return httpadapter.MCP(auth, logger, edit, cfg.Identity.CORSAllowedOrigins, services.APIKeys, resources, store), nil
}

func conversationMatrixRoutes(ctx context.Context, cfg *config.Config, authCfg middleware.AuthConfig,
	store *postgres.Store, source *pgscope.Source, rdb *goredis.Client, coreActor uuid.UUID,
	provider matrixclient.MatrixAuthenticator, index app.MessageSearchIndex, hubs matrixclient.HubOrigins, logger *zap.Logger,
) (*matrixRuntime, error) {
	if cfg.Matrix.ServerName == "" {
		return nil, nil
	}
	envelopes, err := matrixclient.NewEnvelopes(cfg.Matrix, coreActor)
	if err != nil {
		return nil, logging.Diagnostic("initialize Matrix envelopes").Annotate(err)
	}
	tokens, err := matrixclient.NewSyncTokens(devtoken.DecodeKey(cfg.Matrix.Sync.TokenKey))
	if err != nil {
		return nil, logging.Diagnostic("initialize Matrix sync tokens").Annotate(err)
	}
	auth, bearer, err := matrixGuards(authCfg, store, provider, logger)
	if err != nil {
		return nil, err
	}
	gateway, err := matrixclient.NewGateway(auth, bearer, cfg.Identity.PublicBaseURL, hubs)
	if err != nil {
		return nil, logging.Diagnostic("initialize Matrix gateway").Annotate(err)
	}
	if cfg.Matrix.Sync.DBSlots < 1 {
		return nil, logging.Diagnostic("MATRIX_SYNC_DB_SLOTS must be at least 1")
	}
	store = store.WithNativeRoster(postgres.ReadNativeRosterHolders).WithSyncSlots(cfg.Matrix.Sync.DBSlots)
	callsEnabled := cfg.Matrix.Calling.LiveKitServiceURL != ""
	store = store.WithMatrixCalls(callsEnabled)
	if err := startMatrixDeliverySweeper(ctx, store, coreActor, callsEnabled, logger); err != nil {
		return nil, err
	}
	wakes := postgres.NewNativeStreamWakes(source, logger)
	go wakes.Run(ctx)
	typing := redisadapter.NewTyping(rdb, cfg.Matrix.Sync.MaxWait)
	go redisadapter.RunTypingWakes(ctx, rdb, wakes.WakeTyping, logger)
	wire := &matrixclient.SyncRoutes{
		Envelopes: envelopes, Tokens: tokens, Sync: matrixRoomState(store, envelopes.IDs, callsEnabled),
		Calling:    matrixclient.CallProtocol{MatrixCalling: cfg.Matrix.Calling, Tokens: tokens},
		MaxTimeout: cfg.Matrix.Sync.MaxWait, Logger: logger,
		MaxRequestBytes: cfg.Matrix.MaxRequestBytes, Preferences: store, ThreadReads: store, Presence: store,
		Deliveries: store, RoomTags: store, Typing: typing,
	}
	hierarchy := &app.NativeHierarchyService{
		Projection: &app.NativeProjectionService{Repository: store},
		Membership: &app.NativeMembershipService{Repository: store},
	}
	marks, receiptKinds, err := store.MatrixReadMarks(app.WithActor(ctx, app.ActorContext{Requester: coreActor, Effective: coreActor}))
	if err != nil {
		return nil, logging.Diagnostic("bind Matrix read markers").Wrap(err)
	}
	messages := &app.NativeMessageService{Repository: store.NativeMessageWriter(envelopes), Controls: marks}
	markers := &matrixclient.StateHandler{Messages: messages, ReceiptKinds: receiptKinds, IDs: envelopes.IDs,
		Logger: logger, MaxRequestBytes: cfg.Matrix.MaxRequestBytes,
		Typing: &app.NativeTypingService{Repository: store, Store: typing}}
	create := &matrixclient.CreateRoomHandler{
		Conversations: &app.ConversationService{Rooms: store}, IDs: envelopes.IDs,
		Logger: logger, MaxRequestBytes: cfg.Matrix.MaxRequestBytes,
	}
	moderation := &matrixclient.ConversationModerationHandler{
		Conversations: &app.ConversationModerationService{Rooms: store}, IDs: envelopes.IDs,
		Logger: logger, MaxRequestBytes: cfg.Matrix.MaxRequestBytes,
	}
	sends := &matrixclient.SendHandler{Messages: messages, IDs: envelopes.IDs, MaxRequestBytes: cfg.Matrix.MaxRequestBytes, Logger: logger}
	leave := &matrixclient.LeaveRoomHandler{
		Conversations: &app.NativeConversationLeaveService{Repository: store},
		IDs:           envelopes.IDs, Logger: logger, MaxRequestBytes: cfg.Matrix.MaxRequestBytes,
	}
	nativeProfiles := store.NativeSyncProfiles()
	profiles := matrixclient.ProfileRoutes(envelopes.IDs, nativeProfiles, logger)
	directory := matrixclient.RecipientDirectoryRoutes(envelopes.IDs,
		&app.MatrixRecipientDirectory{Rows: store, Profiles: nativeProfiles}, cfg.Matrix.MaxRequestBytes)
	keys := &matrixclient.KeyRoutes{
		Directory: store, IDs: envelopes.IDs, Logger: logger, MaxRequestBytes: cfg.Matrix.MaxRequestBytes,
	}
	devices := matrixclient.DeviceRoutes{Auth: bearer, Directory: store}
	search := &app.MessageSearch{Repo: store, Index: index, Profiles: nativeProfiles}
	routes := func(r chi.Router) {
		r.Post("/v3/logout", bearer.Logout)
		r.Post("/v3/search", wire.MessageSearch(search))
		devices.Mount(r)
		wire.ConversationStrictRoutes(store, wakes)(r)
		wire.Sliding(r, store, wakes, typing)
		wire.RoomReadMarkerRoutes(store)(r)
		wire.HierarchyRoutes(hierarchy)(r)
		markers.ReadMarkerRoutes(r)
		markers.TypingRoutes(r)
		profiles(r)
		directory(r)
		sends.ConversationMessageRoutes(r)
		if callsEnabled || len(cfg.Matrix.Calling.TURNURIs) != 0 {
			(matrixclient.CallRoutes{Events: store, IDs: envelopes.IDs, MaxRequestBytes: cfg.Matrix.MaxRequestBytes}).Mount(r, callsEnabled)
		}
		leave.Routes(r)
		create.Routes(r)
		moderation.Routes(r)
		keys.Routes(r)
	}
	return &matrixRuntime{
		search:  search,
		gateway: gateway,
		routes:  routes,
		peek:    wire.ConversationPeekRoutes(store),
		public:  matrixDiscovery(cfg, wire.Calling, envelopes.IDs),
	}, nil
}

func buildAuthConfig(ctx context.Context, cfg *config.Config, store *postgres.Store, sessionCfg *middleware.SessionConfig) middleware.AuthConfig {
	actorResolver := &app.ActorResolver{Actors: store}
	authCfg := middleware.AuthConfig{
		Session: sessionCfg,
		Dev:     cfg.NonInteractive,
		Resolve: func(ctx context.Context, actorID, kratosID uuid.UUID) (app.ActorContext, error) {
			// Return Core's retryable 503 before Traefik's 30-second ForwardAuth timeout.
			admission, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			return actorResolver.Resolve(admission, actorID, kratosID)
		},
	}
	if cfg.Identity.Enabled {
		authCfg.Bearer = middleware.NewHydraBearer(
			cfg.Identity.OIDC.IssuerURL,
			oidc.NewRemoteKeySet(ctx, cfg.Identity.OIDC.JWKSURL),
			cfg.Identity.OIDC.AudAllowList)
	}
	return authCfg
}

func realMain(parent context.Context) int {
	logging.DiscardStandardLogs()
	ctx, cancel := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if len(os.Args) > 1 && os.Args[1] == "identity" {
		logger := logging.New(os.Stderr, "core", logging.Settings{})
		if err := runIdentityCommand(ctx, os.Args[2:], os.Stdout); err != nil {
			logger.Error("identity command failed", logging.ErrorDetails(logging.Diagnostic("identity command").Annotate(err)))
			return 1
		}
		return 0
	}
	cfg, err := config.LoadCore()
	if err != nil {
		logging.New(os.Stdout, "core", logging.Settings{}).Error("failed to load config", logging.ErrorDetails(logging.Diagnostic("Core configuration").Annotate(err)))
		return 1
	}
	logger := logging.New(os.Stdout, "core", cfg.Logging)
	defer func() { _ = logger.Sync() }()
	restoreLogger := zap.ReplaceGlobals(logger)
	defer restoreLogger()
	stopTracing, err := config.StartTracing(ctx, "core", logger)
	if err != nil {
		logger.Error("server exited with error", logging.ErrorDetails(err))
		return 1
	}
	defer stopTracing()
	if err := runCore(ctx, cfg, logger); err != nil {
		logger.Error("server exited with error", logging.ErrorDetails(logging.Diagnostic("Core runtime").Annotate(err)))
		return 1
	}
	return 0
}

func runCore(ctx context.Context, cfg *config.Config, logger *zap.Logger) error {
	return serveCoreStartup(ctx, fmt.Sprintf(":%d", cfg.Server.Port), cfg.Server.InternalAddress, logger,
		func(ctx context.Context, serve coreServe) error { return startCore(ctx, cfg, logger, serve) })
}

type coreServe func(context.Context, http.Handler, http.Handler) error

// Keep both listeners unready while boot builds the application and registers its outbox consumers.
func serveCoreStartup(ctx context.Context, address, internalAddress string, logger *zap.Logger, start func(context.Context, coreServe) error) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	type routes struct{ public, internal http.Handler }
	var ready atomic.Pointer[routes]
	guard := func(isInternal bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			handlers := ready.Load()
			switch {
			case handlers == nil:
				http.Error(w, "core is not ready", http.StatusServiceUnavailable)
			case isInternal:
				handlers.internal.ServeHTTP(w, r)
			default:
				handlers.public.ServeHTTP(w, r)
			}
		}
	}
	public := &http.Server{Addr: address, Handler: guard(false), ReadHeaderTimeout: 10 * time.Second}
	internal := buildInternalServer(internalAddress, guard(true))
	httpDone := make(chan struct{})
	var httpErr error
	go func() {
		httpErr = serveCoreHTTP(ctx, public, internal, logger)
		stop()
		close(httpDone)
	}()
	startErr := start(ctx, func(running context.Context, public, internal http.Handler) error {
		ready.Store(&routes{public, internal})
		<-running.Done()
		ready.Store(nil)
		stop()
		<-httpDone // Finish serving requests before startup's dependencies are closed.
		return nil
	})
	if ctx.Err() != nil && errors.Is(startErr, context.Canceled) {
		startErr = nil
	}
	stop()
	<-httpDone
	if errors.Is(httpErr, context.Canceled) {
		httpErr = nil
	}
	return errors.Join(startErr, httpErr)
}

func startCore(ctx context.Context, cfg *config.Config, logger *zap.Logger, serve coreServe) error {
	pool, err := openTracedDatabase(ctx, cfg.DB, postgres.QueryTracer(cfg.Logging.RequestTiming))
	if err != nil {
		return err
	}
	defer pool.Close()
	capture, err := openIdentityCapture(ctx, cfg.IdentityCapture, cfg.DB.TransactionTimeout)
	if err != nil {
		return err
	}
	defer capture.close(ctx, cfg.DB.TransactionTimeout, logger)
	broker, closeBroker, err := connectBroker(ctx, cfg.NATSURL, logger)
	if err != nil {
		return err
	}
	defer closeBroker()
	source := pgscope.New(pool)
	store := postgres.NewStore(source, cfg.Policy)
	store.SetLive(broker)
	store.SetFileOrigin(cfg.Identity.PublicBaseURL)
	lookups := postgres.NewIdentityLookups(pgscope.NewIdentityQueries(source), store)
	svc, err := buildSpacesServices(ctx, pool, store, cfg, logger)
	if err != nil {
		return logging.Diagnostic("initialize Core services").Annotate(err)
	}
	ctx = app.WithActor(ctx, app.ActorContext{Requester: svc.CoreServiceActor, Effective: svc.CoreServiceActor})
	logger.Info("database connected")
	rdb, sessionCfg, err := identityInfra(ctx, cfg, lookups, logger)
	if err != nil {
		return err
	}
	svc.actorLifecycle.RevokeBrowserSessions = func(ctx context.Context, subject uuid.UUID) error {
		return redisadapter.RevokeSubjectSessions(ctx, rdb, subject, sessionCfg.AbsoluteTTL)
	}
	defer func() {
		warnOnCloseError(logger, "identity Redis close failed", rdb.Close())
	}()
	identity, err := buildIdentityRuntime(ctx, cfg, store, lookups, logger)
	if err != nil {
		return err
	}
	svc.EmailChange = &app.EmailChangeService{Repository: store, Identities: identity.kratos, Audit: store.Audit()}
	svc.SupportReset = &app.SecondFactorResetService{
		Repository: store, Provider: identity.kratos, RevokeProviderSessions: svc.actorLifecycle.RevokeProviderSessions,
	}
	if err := svc.bootstrap(ctx, store, cfg, logger); err != nil {
		return err
	}
	if err := followPlatformConfiguration(ctx, broker, svc.Config.(*app.PublicConfig), logger); err != nil {
		return logging.Diagnostic("watch platform configuration").Wrap(err)
	}
	if err := capture.initialize(ctx, store, identity.kratos, svc.CoreServiceActor, cfg.DB.TransactionTimeout, logger); err != nil {
		return logging.Diagnostic("kratos capture bootstrap").Wrap(err)
	}
	identity.provider.Capture = capture.service // before serving: sign-in runs one capture attempt for an unlinked or stale identity
	go svc.NeverAttachedFiles.Run(ctx)
	go runSearchMaintenance(ctx, store, svc.outbox.search, logger)
	interval := time.Duration(cfg.Sweep.IntervalS) * time.Second
	retention := map[string]func(context.Context) error{"offer": store.SweepOffers, "attestation": app.ExpireSigningAttempts(store)}
	go (&app.RetentionService{Families: store.RetentionFamilies, Handlers: retention, Actor: svc.CoreServiceActor, Interval: interval, Logger: logger}).Run(ctx)
	go (&app.DraftSweepService{Tx: store, Actor: svc.CoreServiceActor, Interval: interval, Logger: logger}).Run(ctx)
	authCfg := buildAuthConfig(ctx, cfg, store, sessionCfg)
	svc.Offers.Sessions = sessionCfg.Store
	svc.Offers.Policy = session.Policy{GuestIdleTTL: sessionCfg.GuestIdleTTL, GuestAbsoluteTTL: sessionCfg.GuestAbsoluteTTL}
	svc.Live = broker
	es := generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: svc.Services, Cfg: cfg},
	})
	graphql := endSocketsWith(ctx, gqladapter.NewServer(es, cfg.Server.DevMode, false, store.WithQueryRead))
	private := middleware.Auth(authCfg, logger, graphql)
	backoff := app.LoginBackoff{Counters: redisadapter.NewLoginBackoffCounters(rdb)}
	kratosLogin, err := loginBackoffProxy(cfg.Identity.KratosPublicURL, backoff, logger)
	if err != nil {
		return err
	}

	mcpHandler, err := mountMCP(ctx, cfg, authCfg, store, svc.Services, logger, svc.Config.Config)
	if err != nil {
		return err
	}
	deps := routerDeps{
		cfg: cfg, pool: pool, rdb: rdb,
		sessionCfg: sessionCfg,
		private:    private, auth: authCfg, logger: logger,
		ics:          middleware.Auth(authCfg, logger, httpadapter.CalendarICS(svc.Boot, logger)),
		kratosLogin:  kratosLogin,
		offers:       httpadapter.OfferExchangeHandler(svc.Offers, authCfg, logger),
		offerService: svc.Offers,
		mcp:          mcpHandler,
		identity:     identity,
	}
	matrix, err := conversationMatrixRoutes(ctx, cfg, authCfg, store, source, rdb, svc.CoreServiceActor, identity.provider, svc.Search.Index, svc.Boot, logger)
	if err != nil {
		return logging.Diagnostic("mount conversation Matrix").Wrap(err)
	}
	deps.matrix = matrix.mountPublic
	r, err := buildRouter(ctx, deps)
	if err != nil {
		return err
	}

	internal := internalRouter(store, logger)
	internal.Post(httpadapter.LiveAccessRoute(svc.CoreServiceActor, store.LiveAccess))
	internal.Get("/internal/ai/invocations/{invocation}", httpadapter.VCInvocationInput(svc.vcInvocations))
	internal.Method(http.MethodGet, "/metrics", coreMetrics(ctx, pool))
	if err := mountCoreInternalGateway(internal, cfg, authCfg, store, svc.Upload, matrix, graphql, logger); err != nil {
		return logging.Diagnostic("mount Core internal routes").Annotate(err)
	}
	internal.Method(http.MethodPost, kratosLoginResetPath, httpadapter.LoginBackoffReset(backoff, logger))
	return serveWithOutbox(ctx, store, svc.outbox, broker, logger, func(ctx context.Context) error {
		return withNotificationRuntime(ctx, store, svc.notificationDelivery, time.Duration(cfg.Sweep.IntervalS)*time.Second, logger, func(ctx context.Context) error {
			return capture.serve(ctx, func(ctx context.Context) error { return serve(ctx, r, internal) })
		})
	})
}

func matrixGuards(authCfg middleware.AuthConfig, store *postgres.Store, provider matrixclient.MatrixAuthenticator,
	logger *zap.Logger,
) (*matrixclient.SessionAuth, *matrixclient.Auth, error) {
	if authCfg.Session == nil || authCfg.Session.Store == nil {
		return nil, nil, logging.Diagnostic("matrix platform session store is required")
	}
	if provider == nil || authCfg.Resolve == nil {
		return nil, nil, logging.Diagnostic("matrix bearer authority is required")
	}
	auth := &matrixclient.SessionAuth{
		Resolver: middleware.NewSessionResolver(authCfg), Logger: logger, CookieName: authCfg.Session.CookieName,
		Devices: &app.MatrixSessionDeviceService{},
	}
	bearer := &matrixclient.Auth{Provider: provider, Grants: store.DeviceGrants(), Resolve: authCfg.Resolve, Logger: logger}
	return auth, bearer, nil
}

// internalRouter serves file and entity verdicts for the trusted caller's stated actor.
func internalRouter(store *postgres.Store, logger *zap.Logger) chi.Router {
	router := chi.NewRouter()
	router.Use(logging.HTTP(logger, true))
	identityCapture := &app.IdentityCaptureService{Repository: store}
	router.Post("/internal/kratos/second-factor-changed", httpadapter.SecondFactorChange(identityCapture))
	files := &app.FileAccessService{Repository: store, TTL: app.FileVerdictTTL}
	httpadapter.AuthzCheckRoutes(router, files, func(next http.Handler) http.Handler {
		return middleware.RequestID(logger, next)
	})
	httpadapter.CollaborationFileRoutes(router, store.PlaceCollaborationFiles)
	httpadapter.EntityCheckRoutes(router, &app.EntityAuthzCheckService{Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: logger}, Read: store.WithQueryRead})
	return router
}
