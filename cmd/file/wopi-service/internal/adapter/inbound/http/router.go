package http

import (
	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/port"
	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/service"
	"github.com/alkem-io/server-go/internal/logging"
)

// RouterDeps holds dependencies for the router.
type RouterDeps struct {
	TokenSvc         *service.TokenService
	DiscoverySvc     *service.DiscoveryService
	TokenHandler     *TokenHandler
	WOPIHandler      *WOPIHandler
	HealthHandler    *HealthHandler
	DiscoveryHandler *DiscoveryHandler
	ContributionWnd  *service.ContributionWindow
	ProofValidation  bool
	// SaveAuth re-checks every save and rename; nil refuses both.
	SaveAuth port.AuthService
	Logger   *zap.Logger
}

// NewRouter creates and configures the chi router with all routes.
func NewRouter(deps RouterDeps) chi.Router {
	r := chi.NewRouter()

	r.Use(logging.HTTP(deps.Logger, false))

	// Health checks — no auth
	r.Handle("/health", deps.HealthHandler) // readiness: checks DB + NATS
	r.HandleFunc("/live", LiveHandler)      // liveness: process-local only

	// Discovery — no auth (public info)
	r.Handle("/wopi/discovery", deps.DiscoveryHandler)

	// Token issuance — identity supplied by Traefik's alkemio-resolve
	// forwardAuth as X-Alkemio-Actor-Id header.
	r.With(ActorHeaderMiddleware).Post("/wopi/token", deps.TokenHandler.ServeHTTP)

	// Document lock status — read-only query used by alkemio-server's replace-file
	// guard to refuse a backing-file swap while the document is being edited.
	// Identity-gated by the server-trusted actor header (NOT a WOPI access-token
	// route — this is not a Collabora callback). Unlike /wopi/token it does NOT
	// authorize the caller against the document: the only thing exposed is whether
	// the file is currently open for editing (not document-content-sensitive), and
	// the guard cares solely about that fact, not who is asking.
	r.With(ActorHeaderMiddleware).Get("/wopi/files/{fileID}/lock-status", deps.WOPIHandler.LockStatus)

	// WOPI protocol endpoints — access token auth + proof validation
	r.Group(func(sub chi.Router) {
		sub.Use(TokenAuthMiddleware(deps.TokenSvc))
		sub.Use(ProofMiddleware(deps.ProofValidation, deps.DiscoverySvc, deps.Logger))
		// Record active actors per document for contribution windowing.
		// Runs after auth so the validated token is in context.
		sub.Use(ContributionMiddleware(deps.ContributionWnd))
		sub.Use(RecheckMiddleware(deps.SaveAuth, deps.Logger))
		RegisterWOPIRoutes(sub, deps.WOPIHandler)
	})

	return r
}
