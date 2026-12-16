package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru/v2"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
)

// Core's OIDC component: Hydra's login-accept, consent, logout and token hook, plus the
// allowlisted client provisioner/registration broker.
// Core-managed clients have a declared policy. Hydra is the registry for deployment-managed clients.

// HydraAdmin is the provider's admin API as this service uses it.
type HydraAdmin interface {
	LoginRequest(ctx context.Context, challenge string) (*HydraLoginRequest, error)
	AcceptLogin(ctx context.Context, challenge string, a HydraLoginAccept) (string, error)
	RejectLogin(ctx context.Context, challenge string, r HydraReject) (string, error)
	ConsentRequest(ctx context.Context, challenge string) (*HydraConsentRequest, error)
	AcceptConsent(ctx context.Context, challenge string, a HydraConsentAccept) (string, error)
	RejectConsent(ctx context.Context, challenge string, r HydraReject) (string, error)
	AcceptLogout(ctx context.Context, challenge string) (string, error)
	Client(ctx context.Context, id string) (*HydraClient, error)
	CreateClient(ctx context.Context, c *HydraClient) (*HydraClient, error)
	Introspect(ctx context.Context, token string) (*HydraIntrospection, error)
	DeleteConsentSession(ctx context.Context, consentRequestID uuid.UUID) error
	ConsentSessions(ctx context.Context, subject uuid.UUID) ([]uuid.UUID, error)
	Discovery(ctx context.Context) (map[string]any, error)
}

// HydraClient is the subset of a Hydra OAuth2 client core declares and compares. Fields Hydra generates
// (registration_access_token/registration_client_uri, timestamps) are deliberately absent: never stored,
// never returned (d4-hydra-probe.md §2).
type HydraClient struct {
	ClientID                string         `json:"client_id"`
	ClientName              string         `json:"client_name,omitempty"`
	ClientSecret            string         `json:"client_secret,omitempty"`
	GrantTypes              []string       `json:"grant_types"`
	ResponseTypes           []string       `json:"response_types"`
	RedirectURIs            []string       `json:"redirect_uris"`
	PostLogoutRedirectURIs  []string       `json:"post_logout_redirect_uris,omitempty"`
	Scope                   string         `json:"scope"`
	Audience                []string       `json:"audience"`
	TokenEndpointAuthMethod string         `json:"token_endpoint_auth_method"`
	ClientURI               string         `json:"client_uri,omitempty"`
	LogoURI                 string         `json:"logo_uri,omitempty"`
	TosURI                  string         `json:"tos_uri,omitempty"`
	PolicyURI               string         `json:"policy_uri,omitempty"`
	Metadata                map[string]any `json:"metadata,omitempty"`
	// Per-grant token lifespans: Hydra drops the short access/id/refresh_token_lifespan names silently and reads
	// these back normalised ("10m" → "10m0s"), so they are compared as durations (measured on v26.2.0).
	AuthCodeAccessTokenLifespan  string `json:"authorization_code_grant_access_token_lifespan,omitempty"`
	AuthCodeIDTokenLifespan      string `json:"authorization_code_grant_id_token_lifespan,omitempty"`
	AuthCodeRefreshTokenLifespan string `json:"authorization_code_grant_refresh_token_lifespan,omitempty"`
	RefreshAccessTokenLifespan   string `json:"refresh_token_grant_access_token_lifespan,omitempty"`
	RefreshIDTokenLifespan       string `json:"refresh_token_grant_id_token_lifespan,omitempty"`
	RefreshRefreshTokenLifespan  string `json:"refresh_token_grant_refresh_token_lifespan,omitempty"`
}

func (c *HydraClient) lifespans() []string {
	return []string{c.AuthCodeAccessTokenLifespan, c.AuthCodeIDTokenLifespan, c.AuthCodeRefreshTokenLifespan,
		c.RefreshAccessTokenLifespan, c.RefreshIDTokenLifespan, c.RefreshRefreshTokenLifespan}
}

type HydraLoginRequest struct {
	Skip    bool        `json:"skip"`
	Subject *uuid.UUID  `json:"subject,omitempty"`
	Client  HydraClient `json:"client"`
}

type HydraLoginAccept struct {
	Subject     uuid.UUID          `json:"subject"`
	AMR         []string           `json:"amr"`
	ACR         string             `json:"acr,omitempty"`
	Remember    bool               `json:"remember"`
	RememberFor int64              `json:"remember_for"`
	Context     *HydraLoginContext `json:"context,omitempty"`
}

type HydraLoginContext struct {
	AuthenticatedAt int64 `json:"alkemio_authenticated_at,omitempty"`
}

type HydraConsentRequest struct {
	ACR               string            `json:"acr"`
	ConsentRequestID  uuid.UUID         `json:"consent_request_id"`
	Skip              bool              `json:"skip"`
	Subject           uuid.UUID         `json:"subject"`
	Client            HydraClient       `json:"client"`
	RequestedScope    []string          `json:"requested_scope"`
	RequestedAudience []string          `json:"requested_access_token_audience"`
	Context           HydraLoginContext `json:"context"`
	RequestURL        string            `json:"request_url"`
}

type HydraConsentAccept struct {
	GrantScope    []string       `json:"grant_scope"`
	GrantAudience []string       `json:"grant_access_token_audience"`
	Remember      bool           `json:"remember"`
	RememberFor   int64          `json:"remember_for"`
	Session       HydraSessionIn `json:"session"`
}

type HydraSessionIn struct {
	AccessToken map[string]any `json:"access_token,omitempty"`
	IDToken     map[string]any `json:"id_token,omitempty"`
}

type HydraReject struct {
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

// oidcPolicyKey is the Hydra client metadata key carrying the core-written trusted policy reference (admin-only:
// dynamic registration cannot set metadata, probe §1).
const oidcPolicyKey = "alkemio_client_policy"

// rememberFor is how long Hydra remembers a login/consent (seconds): the legacy oidc-service default
// (683c0e8 internal/challenge/service.go:21).
const rememberFor = 3600

// Claim names a declared row may emit: the BFF and bearer middleware read the first three; Synapse's SSO
// mapping (homeserver.yaml user_mapping_provider) reads the actor id, email and both names.
const (
	ClaimActorID         = "alkemio_actor_id"
	ClaimEmail           = "email"
	ClaimEmailVerified   = "email_verified"
	ClaimGivenName       = "given_name"
	ClaimFamilyName      = "family_name"
	claimDisplayName     = "display_name"
	claimAcceptedTerms   = "accepted_terms"
	claimIdentityID      = "identity_id"
	ClaimAuthenticatedAt = "alkemio_authenticated_at"
	ClaimACR             = "acr"
	// ClaimConsentRequestID is stamped into every device-bound grant's access-token ext at consent accept: the grant
	// family's Hydra consent request id, which introspection returns on every token of the family (evidence 067056b8
	// run4) and the device fence revokes by.
	ClaimConsentRequestID = "consent_request_id"
)

// ConsentRule is a row's declared grant: either exactly its declared scopes, or (device-bound Matrix clients,
// D4 §2) the required scopes plus exactly one device scope, then the extra granted scopes.
type ConsentRule struct {
	Scopes        []string       // declared: requestable subset; device-bound: required exactly
	DevicePrefix  string         // non-empty = device-bound
	DevicePattern *regexp.Regexp // the device id grammar (RFC 6749 scope-token, as Matrix v1.15 device IDs use it)
	DeviceRefused string         // provider-specific refused characters (Hydra '|', probe H5b)
	ActAsPrefix   string
	Extra         []string // granted although not requested (offline_access)
}

// OIDCClientRow is one declared client (registry row), deployment placeholders already resolved.
type OIDCClientRow struct {
	PolicyRef string
	Broker    bool // not provisioned at startup (the Matrix client template)
	// ConsentPage: the user confirms consent on the consent page at every authorization. Registered clients get it, as
	// their redirect may belong to anyone, and so do declared native clients, as another app can claim their scheme.
	ConsentPage     bool
	ApplicationType string // declared only; Hydra does not store it (probe §2)
	Client          HydraClient
	Consent         ConsentRule
	Claims          []string
}

// OIDCClients reads the declared rows.
type OIDCClients interface {
	OIDCClients(ctx context.Context) ([]OIDCClientRow, error)
	OIDCClient(ctx context.Context, clientID string) (*OIDCClientRow, error)
}

type oidcIdentity interface {
	Linked(context.Context, uuid.UUID) (uuid.UUID, error)
	Projection(context.Context, uuid.UUID) (LinkedIdentity, error)
}

// loginCapture is one committed capture attempt for a signed-in identity (IdentityCaptureService.CaptureIdentity).
type loginCapture interface {
	CaptureIdentity(context.Context, uuid.UUID) error
}

// OAuthClientID is the opaque client_id from the OAuth protocol.
type OAuthClientID string

// OIDCProvider serves Hydra's challenges and the client broker.
type OIDCProvider struct {
	BFFClientID    OAuthClientID
	Hydra          HydraAdmin
	Sessions       identity.Sessions
	Identities     identity.Provider
	Identity       oidcIdentity
	Capture        loginCapture // nil: sign-in only reads the binding the capture loop wrote
	Admission      ActorAdmissionRepository
	Clients        OIDCClients
	Devices        DeviceGrantWriter
	KratosLoginURL string // browser-facing Kratos login flow start
	LoginURL       string // browser-facing /api/oidc/login
	Issuer         string // the configured issuer, exactly (trailing slash included)
	RegisterURL    string // core's registration broker, advertised as registration_endpoint
	Logger         *zap.Logger

	registered     *lru.Cache[OAuthClientID, *OIDCClientRow] // resolved core-managed clients without a declared row
	registeredOnce sync.Once
}

// ErrNotAdmitted is a refused registration; the error text says why (RFC 7591 §3.2.2 error_description).
var ErrNotAdmitted = errors.New("client metadata not admitted")

// ErrChallengeGone is a login or consent challenge the provider no longer has: unknown, already handled or expired.
// HydraAdmin returns it beside domain.ErrNotFound; a new sign-in recovers from it. Logout challenges and provider data
// that does not decode never carry it.
var ErrChallengeGone = errors.New("provider challenge gone")

// Login accepts a login challenge for the browser's live Kratos session (subject = identity, amr = its actual
// authentication methods); without one the browser goes to the Kratos login flow, which asks for the second step when
// the session still owes it, and returns here. A remembered (skip) login is accepted only for the same live identity.
func (s *OIDCProvider) Login(ctx context.Context, challenge, cookieHeader string) (string, error) {
	lr, err := s.Hydra.LoginRequest(ctx, challenge)
	if err != nil {
		return "", fmt.Errorf("login %s: %w", challenge, err)
	}
	row, err := s.loginRow(ctx, OAuthClientID(lr.Client.ClientID))
	if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrConflict) {
		return s.Hydra.RejectLogin(ctx, challenge, HydraReject{Error: "access_denied", Description: "client registration is unavailable"})
	} else if err != nil {
		return "", fmt.Errorf("login %s: client: %w", challenge, err)
	}
	if s.deviceClientUnavailable(row) {
		return s.Hydra.RejectLogin(ctx, challenge, HydraReject{Error: "access_denied", Description: "device client unavailable"})
	}

	sess, err := s.Sessions.Session(ctx, cookieHeader)
	switch {
	case errors.Is(err, domain.ErrNotFound) && !lr.Skip:
		back := s.LoginURL + "?login_challenge=" + url.QueryEscape(challenge)
		login := s.KratosLoginURL + "?return_to=" + url.QueryEscape(back)
		if errors.Is(err, identity.ErrSecondFactorOwed) {
			login += "&aal=aal2"
		}
		return login, nil
	case errors.Is(err, domain.ErrNotFound):
		return s.Hydra.RejectLogin(ctx, challenge, HydraReject{Error: "login_required", Description: "no live session"})
	case err != nil:
		return "", fmt.Errorf("login %s: session: %w", challenge, err)
	case lr.Skip && (lr.Subject == nil || *lr.Subject != sess.IdentityID):
		return s.Hydra.RejectLogin(ctx, challenge, HydraReject{Error: "login_required", Description: "session changed"})
	}
	if row == nil {
		return s.acceptIdentityLogin(ctx, challenge, sess, loginProof(sess))
	}
	return s.acceptLiveLogin(ctx, challenge, lr, row, sess)
}

// loginActor reads the session identity's actor. When it has none or its projected address differs from the session's,
// one capture attempt commits first and a single re-read takes the winner, so a newly verified user signs in before
// the capture loop reaches the identity. The capture's conflict and lifecycle refusals leave no actor to accept.
func (s *OIDCProvider) loginActor(ctx context.Context, sess *identity.Session) (uuid.UUID, error) {
	linked, err := s.Identity.Projection(ctx, sess.IdentityID)
	current := err == nil && (sess.Email == "" || strings.EqualFold(linked.Email, sess.Email) && linked.EmailVerified == sess.EmailVerified)
	if current || s.Capture == nil || (err != nil && !errors.Is(err, domain.ErrNotFound)) {
		return linked.Actor, err
	}
	if err := s.Capture.CaptureIdentity(ctx, sess.IdentityID); err != nil {
		s.Logger.Warn("login identity capture failed", zap.String("identityID", sess.IdentityID.String()), zap.Error(err))
	}
	return s.Identity.Linked(ctx, sess.IdentityID)
}

func (s *OIDCProvider) acceptLiveLogin(ctx context.Context, challenge string, lr *HydraLoginRequest, row *OIDCClientRow, sess *identity.Session) (string, error) {
	var proof *HydraLoginContext
	actorClaim := slices.Contains(row.Claims, ClaimActorID)
	var actor uuid.UUID
	if actorClaim || row.Consent.DevicePrefix != "" {
		if s.Identity == nil {
			return "", fmt.Errorf("login identity binding unavailable: %w", domain.ErrInvalid)
		}
		linked, err := s.loginActor(ctx, sess)
		if errors.Is(err, domain.ErrNotFound) {
			return s.Hydra.RejectLogin(ctx, challenge, HydraReject{Error: "access_denied", Description: "subject has no linked actor"})
		} else if err != nil {
			return "", fmt.Errorf("login identity binding: %w", err)
		}
		actor = linked
	}
	if actorClaim {
		proof = loginProof(sess)
		if err := s.admitProviderAuthentication(ctx, actor, sess.IdentityID, proof.AuthenticatedAt, OAuthClientID(lr.Client.ClientID)); errors.Is(err, domain.ErrNotFound) {
			if !lr.Skip {
				back := s.LoginURL + "?login_challenge=" + url.QueryEscape(challenge)
				return s.KratosLoginURL + "?refresh=true&return_to=" + url.QueryEscape(back), nil
			}
			return s.Hydra.RejectLogin(ctx, challenge, HydraReject{Error: "login_required", Description: "new authentication required"})
		} else if err != nil {
			return "", fmt.Errorf("login actor admission: %w", err)
		}
	}
	if !lr.Skip && row.Consent.DevicePrefix != "" {
		if err := s.retireClaimingGrants(ctx, sess.IdentityID, lr.Client.ClientID); err != nil {
			return "", fmt.Errorf("login %s: %w", challenge, err)
		}
	}
	return s.acceptIdentityLogin(ctx, challenge, sess, proof)
}

func (s *OIDCProvider) acceptIdentityLogin(ctx context.Context, challenge string, sess *identity.Session, proof *HydraLoginContext) (string, error) {
	return s.Hydra.AcceptLogin(ctx, challenge, HydraLoginAccept{
		Subject: sess.IdentityID, AMR: sess.Methods, ACR: sess.Assurance, Remember: true, RememberFor: rememberFor, Context: proof,
	})
}

func loginProof(sess *identity.Session) *HydraLoginContext {
	proof := &HydraLoginContext{}
	if !sess.AuthenticatedAt.IsZero() {
		proof.AuthenticatedAt = sess.AuthenticatedAt.Unix()
	}
	return proof
}

func (s *OIDCProvider) admitProviderAuthentication(ctx context.Context, actor, subject uuid.UUID, seconds int64, clientID OAuthClientID) error {
	if s.Admission == nil {
		return fmt.Errorf("provider actor admission unavailable: %w", domain.ErrUnavailable)
	}
	authentication := SessionInfo{Authenticated: true}
	if seconds > 0 {
		issued := time.Unix(seconds, 0).UTC()
		authentication.IssuedAt = &issued
	}
	if clientID == s.BFFClientID {
		authentication.FirstPartyAuthAt = cmp.Or(authentication.IssuedAt, new(time.Time))
	}
	_, err := s.Admission.AdmitActor(WithActor(ctx, ActorContext{Requester: actor, Effective: actor, Authentication: authentication}), actor, &subject, false)
	return err
}

func (s *OIDCProvider) retireClaimingGrants(ctx context.Context, subject uuid.UUID, clientID string) error {
	if subject == uuid.Nil || clientID == "" {
		return errors.New("fresh login without a subject or client")
	}
	grants, err := s.Devices.ClaimingDeviceGrants(ctx, subject, clientID)
	if err != nil {
		return fmt.Errorf("list claiming device grants: %w", err)
	}
	for _, grant := range grants {
		confirmed, err := s.RevokeDeviceGrant(ctx, grant, "")
		if err != nil {
			return err
		}
		if !confirmed {
			return fmt.Errorf("claiming family %s revocation is unconfirmed", grant.ConsentRequestID)
		}
	}
	return nil
}

func (s *OIDCProvider) Logout(ctx context.Context, challenge string) (string, error) {
	return s.Hydra.AcceptLogout(ctx, challenge)
}

func (s *OIDCProvider) row(ctx context.Context, clientID string) (*OIDCClientRow, error) {
	row, err := s.Clients.OIDCClient(ctx, clientID)
	if errors.Is(err, domain.ErrNotFound) {
		return s.registeredClient(ctx, OAuthClientID(clientID))
	}
	return row, err
}

func (s *OIDCProvider) registeredRow(ctx context.Context, clientID string) (*OIDCClientRow, error) {
	row, err := s.row(ctx, clientID)
	if err != nil {
		return nil, err
	}
	got, err := s.Hydra.Client(ctx, clientID)
	if err != nil {
		return row, err
	}
	if !sameClient(row, got) {
		return row, fmt.Errorf("provider client %s differs from its declaration: %w", clientID, domain.ErrConflict)
	}
	return row, nil
}

func (s *OIDCProvider) loginRow(ctx context.Context, clientID OAuthClientID) (*OIDCClientRow, error) {
	row, err := s.registeredRow(ctx, string(clientID))
	if row == nil && errors.Is(err, domain.ErrNotFound) {
		return nil, s.hydraManagedClient(ctx, clientID)
	}
	return row, err
}

func (s *OIDCProvider) deviceClientUnavailable(row *OIDCClientRow) bool {
	return row != nil && row.Consent.DevicePrefix != "" && (s.Identity == nil || s.Devices == nil)
}

// VerifyBrowserClient checks the existing BFF client without provisioning it.
func (s *OIDCProvider) VerifyBrowserClient(ctx context.Context, clientID string) error {
	row, err := s.registeredRow(ctx, clientID)
	if err != nil {
		return err
	}
	if row.Broker || row.Consent.DevicePrefix != "" || !slices.Contains(row.Claims, ClaimActorID) {
		return fmt.Errorf("client %s is not a declared actor browser client: %w", clientID, domain.ErrInvalid)
	}
	return nil
}

// ConsentPage names what the user grants a client before its consent is accepted.
type ConsentPage struct {
	ClientName, ClientURI, Redirect string
}

// ErrConsentUnconfirmed is a consent-page client's consent that the user has not confirmed on the consent page.
var ErrConsentUnconfirmed = errors.New("consent not confirmed by the user")

// ConsentPrompt returns the page to show when the challenge's client needs the user's confirmation; other first-party
// and deployment-managed clients need none.
func (s *OIDCProvider) ConsentPrompt(ctx context.Context, challenge string) (*ConsentPage, error) {
	cr, err := s.Hydra.ConsentRequest(ctx, challenge)
	if err != nil {
		return nil, fmt.Errorf("consent %s: %w", challenge, err)
	}
	row, err := s.row(ctx, cr.Client.ClientID)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && !row.ConsentPage) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("consent %s: %w", challenge, err)
	}
	redirect := ""
	if u, err := url.Parse(cr.RequestURL); err == nil {
		redirect = u.Query().Get("redirect_uri")
	}
	if redirect == "" && len(cr.Client.RedirectURIs) > 0 {
		redirect = cr.Client.RedirectURIs[0]
	}
	return &ConsentPage{ClientName: cr.Client.ClientName, ClientURI: cr.Client.ClientURI, Redirect: redirect}, nil
}

// DenyConsent ends the authorization the user cancelled on the consent page: nothing is granted, no device is claimed.
func (s *OIDCProvider) DenyConsent(ctx context.Context, challenge string) (string, error) {
	return s.Hydra.RejectConsent(ctx, challenge, HydraReject{Error: "access_denied", Description: "the user cancelled"})
}

// Consent applies Core's policy for its clients, or the grant Hydra approved for a deployment-managed client.
// An openly registered client's consent needs the user's confirmation on the consent page.
func (s *OIDCProvider) Consent(ctx context.Context, challenge string, confirmed bool) (string, error) {
	cr, err := s.Hydra.ConsentRequest(ctx, challenge)
	if err != nil {
		return "", fmt.Errorf("consent %s: %w", challenge, err)
	}
	reject := func(ctx context.Context, why string) (string, error) {
		s.Logger.Info("consent refused", zap.String("clientID", cr.Client.ClientID), zap.String("reason", why))
		return s.Hydra.RejectConsent(ctx, challenge, HydraReject{Error: "access_denied", Description: why})
	}
	row, err := s.row(ctx, cr.Client.ClientID)
	if errors.Is(err, domain.ErrNotFound) {
		return s.hydraManagedConsent(ctx, challenge, cr, reject)
	} else if err != nil {
		return "", fmt.Errorf("consent %s: %w", challenge, err)
	}
	if row.ConsentPage && !confirmed {
		return "", ErrConsentUnconfirmed
	}
	grant, why := s.consentGrant(row, cr)
	if why != "" {
		return reject(ctx, why)
	}
	claims, err := s.claims(ctx, row, cr)
	if errors.Is(err, domain.ErrNotFound) {
		return reject(ctx, "subject has no identity")
	} else if err != nil {
		return "", fmt.Errorf("consent %s: %w", challenge, err)
	}
	var device *DeviceGrant
	if row.Consent.DevicePrefix != "" {
		var why string
		if device, why, err = s.claimDevice(ctx, cr, row, grant); why != "" {
			return reject(ctx, why)
		} else if err != nil {
			return "", fmt.Errorf("consent %s: %w", challenge, err)
		}
	}

	accept := HydraConsentAccept{GrantScope: grant, GrantAudience: row.Client.Audience, Remember: true, RememberFor: rememberFor,
		Session: tokenClaims(claims, cr.ACR, device)}
	if row.ConsentPage { // confirmed on every authorization, never remembered
		accept.Remember, accept.RememberFor = false, 0
	}
	redirect, err := s.Hydra.AcceptConsent(ctx, challenge, accept)
	if err != nil {
		return "", fmt.Errorf("consent %s: %w", challenge, err)
	}
	return redirect, nil
}

// consentGrant is the scope the client's declaration grants for the request, or why it grants nothing.
func (s *OIDCProvider) consentGrant(row *OIDCClientRow, cr *HydraConsentRequest) ([]string, string) {
	if s.deviceClientUnavailable(row) {
		return nil, "device client unavailable"
	}
	if !sameClient(row, &cr.Client) {
		return nil, "client provenance does not match its declaration"
	}
	grant, why := row.Consent.grant(cr.RequestedScope)
	if why == "" && !subset(cr.RequestedAudience, row.Client.Audience) {
		why = "audience not declared"
	}
	return grant, why
}

// Hydra adds flow ACR to the ID token. Only the access token needs it stamped into its consent claims.
func tokenClaims(claims map[string]any, acr string, device *DeviceGrant) HydraSessionIn {
	id, access := claims, claims
	if claims[ClaimActorID] == nil {
		acr = ""
	}
	if acr != "" || device != nil || claims[claimAcceptedTerms] != nil {
		access = maps.Clone(claims)
		delete(access, claimAcceptedTerms)
	}
	if claims[claimIdentityID] != nil {
		id = maps.Clone(claims)
		delete(id, claimIdentityID)
	}
	if acr != "" {
		access[ClaimACR] = acr
	}
	if device != nil {
		access[ClaimConsentRequestID] = device.ConsentRequestID
	}
	return HydraSessionIn{AccessToken: access, IDToken: id}
}

// promoteExchanged marks the device family a consent claimed live at its authorization-code exchange: a device is
// live and listed only once the client holds a token for it, as MAS creates the device at the code exchange
// (matrix-authentication-service v1.31.0, crates/handlers/src/oauth2/token.rs:529-605). A sign-in abandoned after
// consent stays claiming and never authorizes or lists the device. A revoked or foreign family denies the exchange.
func (s *OIDCProvider) promoteExchanged(ctx context.Context, row *OIDCClientRow, in *HydraHookRequest) error {
	actor, err := s.linkedTokenActor(ctx, in.Session.IDToken.Subject)
	if err != nil {
		return err
	}
	// At the code exchange Hydra sends the authorization's requested scopes; it adds the granted ones only after the
	// hook (fosite flow_authorize_code_token.go:63 and :132 in Hydra v26.2.0), so the declared rule rebuilds the grant.
	grant, why := row.Consent.grant(in.Request.RequestedScopes)
	device, ok := row.Consent.device(grant)
	family, _ := uuid.Parse(fmt.Sprint(in.Session.Extra[ClaimConsentRequestID]))
	if why != "" || !ok || family == uuid.Nil {
		return fmt.Errorf("exchange without its device or consent family: %w", ErrTokenDenied)
	}
	g := DeviceGrant{DeviceGrantRef: DeviceGrantRef{ClientID: row.Client.ClientID, ConsentRequestID: family},
		RequesterID: actor, EffectiveID: actor, DeviceID: device}
	err = s.Devices.PromoteDeviceGrant(WithActor(ctx, ActorContext{Requester: actor, Effective: actor}), g)
	if errors.Is(err, domain.ErrConflict) || errors.Is(err, domain.ErrInvalid) { // another family, or the terminal revoked
		return fmt.Errorf("device grant is revoked or of another family: %w", ErrTokenDenied)
	}
	return err
}

// claimDevice records a device grant's family as claiming before the provider accepts it:
// the requester is the subject's linked actor, as whom the device acts. A device bound to another family, or revoked,
// is refused with a reason; a fresh sign-in is a fresh device.
func (s *OIDCProvider) claimDevice(ctx context.Context, cr *HydraConsentRequest, row *OIDCClientRow, grant []string) (*DeviceGrant, string, error) {
	device, ok := row.Consent.device(grant)
	if !ok || cr.ConsentRequestID == uuid.Nil {
		return nil, "", errors.New("device grant without its device or consent request id")
	}
	if cr.Subject == uuid.Nil {
		return nil, "subject has no identity", nil
	}
	requester, err := s.Identity.Linked(ctx, cr.Subject)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, "subject has no linked actor", nil
	} else if err != nil {
		return nil, "", err
	}
	g := DeviceGrant{DeviceGrantRef: DeviceGrantRef{ClientID: row.Client.ClientID, ConsentRequestID: cr.ConsentRequestID},
		RequesterID: requester, EffectiveID: requester, Subject: cr.Subject, DeviceID: device}
	ctx = WithActor(ctx, ActorContext{Requester: requester, Effective: requester})
	g.State, err = s.Devices.ClaimDeviceGrant(ctx, g)
	switch {
	case errors.Is(err, domain.ErrConflict):
		return nil, "device is bound to another grant", nil
	case err != nil:
		return nil, "", err
	case g.State == DeviceGrantRevoked:
		return nil, "device grant is revoked", nil
	}
	return &g, "", nil
}

// grant returns the declared grant for the requested scopes, or why it is refused.
func (r ConsentRule) grant(requested []string) ([]string, string) {
	if selected, err := r.ActAs(requested); err != nil || selected != nil {
		return nil, "acting identity is unavailable or invalid"
	}
	if r.DevicePrefix == "" {
		for _, sc := range requested {
			if !slices.Contains(r.Scopes, sc) {
				return nil, "scope not declared: " + sc
			}
		}
		return append(slices.Clone(requested), r.Extra...), ""
	}
	return r.deviceGrant(requested)
}

func (r ConsentRule) deviceGrant(requested []string) ([]string, string) {
	var device string
	for _, sc := range requested {
		switch {
		case slices.Contains(r.Scopes, sc):
		case strings.HasPrefix(sc, r.DevicePrefix) && device == "":
			device = sc
		default:
			return nil, "scope not declared or second device: " + sc
		}
	}
	id := strings.TrimPrefix(device, r.DevicePrefix)
	if device == "" || r.DevicePattern == nil || !r.DevicePattern.MatchString(id) || strings.ContainsAny(id, r.DeviceRefused) {
		return nil, "exactly one valid device scope required"
	}
	for _, need := range r.Scopes {
		if !slices.Contains(requested, need) {
			return nil, "required scope missing: " + need
		}
	}
	return append(append(slices.Clone(r.Scopes), device), r.Extra...), ""
}

// permits reports whether a stored grant is still exactly one this rule gives.
func (r ConsentRule) permits(granted []string) bool {
	requested := slices.DeleteFunc(slices.Clone(granted), func(sc string) bool { return slices.Contains(r.Extra, sc) })
	g, why := r.grant(requested)
	return why == "" && sameSet(g, granted)
}

// claims builds the row's declared claim set for a Kratos subject. The actor id goes through the existing
// read-only identity binding; rows without it never touch actors.
func (s *OIDCProvider) claims(ctx context.Context, row *OIDCClientRow, consent *HydraConsentRequest) (map[string]any, error) {
	subject := consent.Subject
	out := map[string]any{}
	if len(row.Claims) == 0 {
		return out, nil
	}
	var err error
	if slices.Contains(row.Claims, ClaimActorID) {
		if s.Identity == nil {
			return nil, fmt.Errorf("identity binding unavailable: %w", domain.ErrInvalid)
		}
		actor, err := s.Identity.Linked(ctx, subject)
		if err != nil {
			return nil, err
		}
		out[ClaimActorID] = actor
		if consent.Context.AuthenticatedAt > 0 {
			out[ClaimAuthenticatedAt] = consent.Context.AuthenticatedAt
		}
	}
	var idn *identity.Identity
	for _, c := range row.Claims {
		if c == ClaimActorID {
			continue
		}
		if idn == nil {
			if idn, err = s.Identities.Identity(ctx, subject); err != nil {
				return nil, err
			}
		}
		switch c {
		case ClaimEmail:
			out[c] = idn.Email
			legacyProfileClaims(out, subject, idn)
		case ClaimEmailVerified:
			out[c] = idn.EmailVerified
		case ClaimGivenName:
			out[c] = idn.FirstName
		case ClaimFamilyName:
			out[c] = idn.LastName
		default:
			return nil, fmt.Errorf("claim %q not supported: %w", c, domain.ErrInvalid)
		}
	}
	return out, nil
}

// legacyProfileClaims augments the existing identity profile grant.
func legacyProfileClaims(out map[string]any, subject uuid.UUID, idn *identity.Identity) {
	name := strings.TrimSpace(strings.TrimSpace(idn.FirstName) + " " + strings.TrimSpace(idn.LastName))
	out[claimDisplayName] = cmp.Or(strings.TrimSpace(idn.DisplayName), name)
	out[claimIdentityID] = subject
	if idn.Terms != nil {
		out[claimAcceptedTerms] = *idn.Terms
	}
}

// sameClient compares the provider-held client with its declaration, including the core-written policy reference.
func sameClient(row *OIDCClientRow, got *HydraClient) bool {
	if got == nil {
		return false
	}
	want := row.Client
	ref, _ := got.Metadata[oidcPolicyKey].(string)
	for _, field := range [][2]string{
		{got.ClientID, want.ClientID}, {ref, row.PolicyRef},
		{got.ClientName, want.ClientName}, {got.Scope, want.Scope},
		{got.TokenEndpointAuthMethod, want.TokenEndpointAuthMethod},
		{got.ClientURI, want.ClientURI}, {got.LogoURI, want.LogoURI},
		{got.TosURI, want.TosURI}, {got.PolicyURI, want.PolicyURI},
	} {
		if field[0] != field[1] {
			return false
		}
	}
	return sameSet(got.GrantTypes, want.GrantTypes) && sameSet(got.ResponseTypes, want.ResponseTypes) &&
		sameSet(got.RedirectURIs, want.RedirectURIs) && sameSet(got.PostLogoutRedirectURIs, want.PostLogoutRedirectURIs) &&
		sameSet(got.Audience, want.Audience) && slices.EqualFunc(got.lifespans(), want.lifespans(), sameDuration)
}

func sameDuration(a, b string) bool {
	if a == "" || b == "" {
		return a == b
	}
	da, errA := time.ParseDuration(a)
	db, errB := time.ParseDuration(b)
	return errA == nil && errB == nil && da == db
}

func sameSet(a, b []string) bool {
	return len(a) == len(b) && subset(a, b) && subset(b, a)
}

func subset(a, b []string) bool {
	return !slices.ContainsFunc(a, func(x string) bool { return !slices.Contains(b, x) })
}
