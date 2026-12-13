package oidc

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	hydraapi "github.com/ory/hydra-client-go/v2"
	"go.uber.org/zap"

	"github.com/alkem-io/oidc-service/internal/alkemio"
	"github.com/alkem-io/oidc-service/internal/audit"
	"github.com/alkem-io/oidc-service/internal/challenge"
	"github.com/alkem-io/oidc-service/internal/config"
	"github.com/alkem-io/oidc-service/internal/hydra"
	"github.com/alkem-io/oidc-service/internal/kratos"
	"github.com/alkem-io/oidc-service/internal/maintenance"
	"github.com/alkem-io/oidc-service/internal/server"
	"github.com/alkem-io/oidc-service/internal/webhook"
)

// Options supplies process settings and native policy to the imported router.
type Options struct {
	HydraAdminURL, KratosAdminURL, KratosPublicURL             string
	KratosBrowserURL, LoginReturnURL, SessionCookie, AuthToken string
	ReadinessTimeout, RetryAfter                               time.Duration
	Maintenance                                                bool
	Logger                                                     *zap.Logger
	Audit                                                      io.Writer
	Resolve                                                    func(context.Context, string) (string, error)
	Login                                                      func(context.Context, string, string) (Login, error)
	Consent                                                    func(context.Context, string) (Consent, error)
	TokenHook                                                  http.Handler
}

type Login struct {
	Subject, Redirect string
	Skip              bool
	AMR               []string
	ACR               string
	AuthenticatedAt   int64
}

type Consent struct {
	Subject, Redirect    string
	Scope, Audience      []string
	IDToken, AccessToken map[string]any
	Accepted             func(context.Context) error
}

// New mounts the legacy routes, validation, challenge lifecycle and webhook.
func New(opts Options) (http.Handler, error) {
	h, err := hydra.NewClient(hydra.Config{AdminURL: opts.HydraAdminURL, AuthToken: opts.AuthToken})
	if err != nil {
		return nil, err
	}
	k, err := kratos.NewClient(kratos.Config{AdminURL: opts.KratosAdminURL, AuthToken: opts.AuthToken})
	if err != nil {
		return nil, err
	}
	sessions, err := kratos.NewSessionResolver(kratos.SessionConfig{
		PublicURL: opts.KratosPublicURL, Timeout: opts.ReadinessTimeout, CookieName: opts.SessionCookie,
	})
	if err != nil {
		return nil, err
	}
	client, err := challenge.NewHydraOAuth2Client(h.Admin().OAuth2API)
	if err != nil {
		return nil, err
	}
	resolver := bindingResolver(opts.Resolve)
	events := audit.NewEmitter(opts.Audit)
	svc, err := challenge.NewService(challenge.Options{
		Hydra: nativeHydra{HydraClient: client}, Identity: challenge.NewIdentityMapper(k.Admin().IdentityAPI),
		Alkemio: resolver, Audit: events, Logger: challenge.NewZapLoggerAdapter(opts.Logger),
	})
	if err != nil {
		return nil, err
	}
	return newRouter(opts, k, sessions, &nativeChallenge{Service: svc, opts: opts}, resolver, events)
}

func newRouter(opts Options, k *kratos.Client, sessions *kratos.SessionResolver, svc challenge.Service, resolver bindingResolver, events *audit.Emitter) (http.Handler, error) {
	admin, err := webhook.NewKratosAdminClient(k.Admin())
	if err != nil {
		return nil, err
	}
	stamp, err := webhook.NewHandler(webhook.HandlerConfig{Resolver: resolver, Kratos: admin, Logger: opts.Logger})
	if err != nil {
		return nil, err
	}
	settings := config.MaintenanceState{Enabled: opts.Maintenance}
	if opts.RetryAfter > 0 {
		settings.RetryAfter = &opts.RetryAfter
	}
	router := server.NewRouter(server.Options{
		Logger: opts.Logger, Maintenance: maintenance.NewState(settings), Challenge: svc,
		SessionResolver: sessions, SessionCookie: opts.SessionCookie, KratosBrowserURL: opts.KratosBrowserURL,
		LoginReturnBaseURL: opts.LoginReturnURL, HydraAdminURL: opts.HydraAdminURL, KratosAdminURL: opts.KratosAdminURL,
		WebhookHandler: stamp, Audit: events,
	})
	// Hydra v26 supplies a different token-hook payload. Replace only that
	// transport while retaining the legacy router's maintenance and request context.
	mux := router.(chi.Router)
	mux.Method(http.MethodPost, "/oidc/token-hook", opts.TokenHook)
	mux.Method(http.MethodPost, "/v1/oidc/token-hook", opts.TokenHook)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		router.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), cookiesKey{}, r.Header.Get("Cookie"))))
	}), nil
}

type bindingResolver func(context.Context, string) (string, error)

func (r bindingResolver) Resolve(ctx context.Context, id string) (*alkemio.IdentityMapping, error) {
	actor, err := r(ctx, id)
	if err != nil {
		return nil, err
	}
	if actor == "" {
		return nil, alkemio.ErrNotFound
	}
	return &alkemio.IdentityMapping{ActorID: actor}, nil
}

// NativeFailure conveys the policy gate's safe client response.
func NativeFailure(status int, code string) error {
	return challenge.NewError(status, code, http.StatusText(status), "", nil)
}

type cookiesKey struct{}
type loginKey struct{}
type consentKey struct{}

type nativeChallenge struct {
	challenge.Service
	opts Options
}

func (s *nativeChallenge) ResolveLogin(ctx context.Context, id string) (*challenge.Resolution, error) {
	cookie, _ := ctx.Value(cookiesKey{}).(string)
	result, err := s.opts.Login(ctx, id, cookie)
	if err != nil {
		return nil, err
	}
	if result.Redirect != "" {
		return &challenge.Resolution{RedirectURL: result.Redirect}, nil
	}
	return s.Service.ResolveLogin(context.WithValue(ctx, loginKey{}, result), id)
}

func (s *nativeChallenge) ResolveConsent(ctx context.Context, id string) (*challenge.Resolution, error) {
	result, err := s.opts.Consent(ctx, id)
	if err != nil {
		return nil, err
	}
	if result.Redirect != "" {
		return &challenge.Resolution{RedirectURL: result.Redirect}, nil
	}
	return s.Service.ResolveConsent(context.WithValue(ctx, consentKey{}, result), id)
}

type nativeHydra struct{ challenge.HydraClient }

func (h nativeHydra) GetLoginRequest(ctx context.Context, id string) (*hydraapi.OAuth2LoginRequest, *http.Response, error) {
	login, ok := ctx.Value(loginKey{}).(Login)
	if !ok {
		return nil, nil, fmt.Errorf("login has no native admission")
	}
	return &hydraapi.OAuth2LoginRequest{Challenge: id, Skip: login.Skip, Subject: login.Subject}, nil, nil
}

func (h nativeHydra) AcceptLoginRequest(ctx context.Context, id string, input *hydraapi.AcceptOAuth2LoginRequest) (*hydraapi.OAuth2RedirectTo, *http.Response, error) {
	login, ok := ctx.Value(loginKey{}).(Login)
	if !ok || input.GetSubject() != login.Subject {
		return nil, nil, fmt.Errorf("login subject differs from native admission")
	}
	input.SetAcr(login.ACR)
	input.SetAmr(login.AMR)
	if login.AuthenticatedAt > 0 {
		proof, _ := input.GetContext().(map[string]any)
		if proof == nil {
			proof = make(map[string]any)
		}
		proof["alkemio_authenticated_at"] = login.AuthenticatedAt
		input.SetContext(proof)
	}
	return h.HydraClient.AcceptLoginRequest(ctx, id, input)
}

func (h nativeHydra) GetConsentRequest(ctx context.Context, id string) (*hydraapi.OAuth2ConsentRequest, *http.Response, error) {
	consent, ok := ctx.Value(consentKey{}).(Consent)
	if !ok {
		return nil, nil, fmt.Errorf("consent has no native admission")
	}
	return &hydraapi.OAuth2ConsentRequest{Challenge: id, Subject: &consent.Subject,
		RequestedScope: consent.Scope, RequestedAccessTokenAudience: consent.Audience}, nil, nil
}

func (h nativeHydra) AcceptConsentRequest(ctx context.Context, id string, input *hydraapi.AcceptOAuth2ConsentRequest) (*hydraapi.OAuth2RedirectTo, *http.Response, error) {
	consent, ok := ctx.Value(consentKey{}).(Consent)
	if !ok {
		return nil, nil, fmt.Errorf("consent has no native admission")
	}
	// The native declaration remains authoritative for claims. The legacy
	// service still owns the request context, remember flag and redirect.
	var session hydraapi.AcceptOAuth2ConsentRequestSession
	if len(consent.IDToken) > 0 {
		session.IdToken = consent.IDToken
	}
	if len(consent.AccessToken) > 0 {
		session.AccessToken = consent.AccessToken
	}
	input.SetSession(session)
	target, response, err := h.HydraClient.AcceptConsentRequest(ctx, id, input)
	if err == nil && consent.Accepted != nil {
		err = consent.Accepted(ctx)
	}
	return target, response, err
}
