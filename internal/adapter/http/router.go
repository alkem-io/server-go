// Package http is the inbound REST adapter (003): the OIDC BFF endpoints and
// the internal service endpoints, symmetric to the graphql adapter. No
// business logic — handlers delegate to app services and the session port.
package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/devtoken"
	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/session"
)

// Deps wires the adapter.
type Deps struct {
	Session                 *middleware.SessionConfig
	OIDC                    config.OIDC
	PreAuthKey              string // raw env value; decoded here
	AbsoluteTTL             time.Duration
	AppHandoffs             session.AppHandoffStore
	PublicOrigin            string // browser-facing origin shared by native sign-in and Matrix device management
	KratosSessionCookieName string
	SecondFactorWays        func(context.Context, uuid.UUID) (int, error)
	SecondFactorStatus      func(context.Context, app.ActorContext, bool) (app.SecondFactorRequirement, error)
	// Auth is the chain wrapper — forward-auth resolves the actor
	// through the exact same chain the GraphQL mounts use.
	Auth func(http.Handler) http.Handler
	// OIDCProvider serves Hydra login/consent/logout and the privately gated hook.
	OIDCProvider *app.OIDCProvider
	Offers       *app.OfferService
	Matrix       config.Matrix
	Logger       *zap.Logger

	MatrixDeviceDirectory app.MatrixDeviceDirectory
	MatrixBrowserActor    func(context.Context, uuid.UUID, uuid.UUID) (app.ActorContext, error)
	// WakeActorSyncs wakes a signed-out actor's syncs, so its sync streams check their admission at once (#22).
	WakeActorSyncs func(context.Context, uuid.UUID) error
}

// Routes registers BFF sessions, Hydra challenges and Matrix OAuth discovery and registration.
// Issuer discovery runs before any route is mounted.
func Routes(ctx context.Context, r chi.Router, d Deps) error {
	if d.Session == nil || d.Session.Store == nil || d.Logger == nil || d.SecondFactorWays == nil || d.SecondFactorStatus == nil ||
		d.WakeActorSyncs == nil {
		return fmt.Errorf("BFF session dependencies are required")
	}
	oc, err := newOIDCClient(ctx, d.OIDC)
	if err != nil {
		return err
	}
	bff := &bffHandlers{
		oidc:             oc,
		sc:               d.Session,
		preAuthKey:       devtoken.DecodeKey(d.PreAuthKey),
		absoluteTTL:      d.AbsoluteTTL,
		leeway:           time.Duration(d.OIDC.RefreshLeewayS) * time.Second,
		logger:           d.Logger,
		appHandoffs:      d.AppHandoffs,
		appURLScheme:     appURLSchemeFor(d.PublicOrigin),
		offers:           d.Offers,
		kratosCookieName: d.KratosSessionCookieName,
		secondFactorWays: d.SecondFactorWays,
		secondFactor:     d.SecondFactorStatus,
		wakeSyncs:        d.WakeActorSyncs,
	}
	r.Get("/api/auth/oidc/login", bff.login)
	r.Get("/api/auth/oidc/callback", bff.callback)
	r.Get("/api/auth/oidc/refresh", bff.refresh)
	r.Get("/api/auth/oidc/logout", bff.logout)
	r.Get("/oidc/end_session", bff.endSession)
	r.Get("/v1/oidc/end_session", bff.endSession)
	r.Get("/api/auth/oidc/id-token-hint", bff.idTokenHint)
	r.Get("/api/auth/oidc/app-handoff", bff.redeemAppHandoff)

	if d.OIDCProvider != nil {
		if err := mountClassicLogin(ctx, r, d, oc, bff.preAuthKey); err != nil {
			return err
		}
		account, err := mountMatrixDeviceManagement(r, d)
		if err != nil {
			return err
		}
		op := &oidcProviderHandlers{svc: d.OIDCProvider, logger: d.Logger, matrixAccount: account,
			sc: d.Session, kratosCookieName: d.KratosSessionCookieName}
		r.Get("/api/oidc/login", op.login)
		r.Get("/api/oidc/consent", op.consent)
		r.Post("/api/oidc/consent", op.consentDecision)
		r.Get("/api/oidc/logout", op.logout)
		r.Get("/_matrix/client/v1/auth_metadata", op.authMetadata)
		r.Get("/_matrix/client/unstable/org.matrix.msc2965/auth_metadata", op.authMetadata)
		r.Post("/api/oidc/register", op.register)
		r.Options("/api/oidc/register", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		r.Post("/api/oidc/hook", op.hook)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]any{"error": code, "errorId": logging.ErrorID(w, code)})
}
