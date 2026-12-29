package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"

	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru/v2"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
)

// ClientRegistration is the registration metadata the broker reads (RFC 7591 subset); other fields are ignored, as
// RFC 7591 §2 requires, and never reach the provider.
type ClientRegistration struct {
	ClientName              string   `json:"client_name"`
	ApplicationType         string   `json:"application_type,omitempty"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	RedirectURIs            []string `json:"redirect_uris"`
	ResponseTypes           []string `json:"response_types"`
	GrantTypes              []string `json:"grant_types"`
	ClientURI               string   `json:"client_uri,omitempty"`
	LogoURI                 string   `json:"logo_uri,omitempty"`
	TosURI                  string   `json:"tos_uri,omitempty"`
	PolicyURI               string   `json:"policy_uri,omitempty"`
}

// RegisteredClient is the broker's answer: the registered metadata and its provider client id.
type RegisteredClient struct {
	ClientID string `json:"client_id"`
	ClientRegistration
}

// MatrixClientTemplate names the declared row whose policy every registered Matrix client gets: scope, audience, token
// lifespans, the matrix-device consent rule and no claims. It is never a provider client itself.
const MatrixClientTemplate = "matrix-client"

// Register is open dynamic client registration (RFC 7591, MSC2966) for Matrix clients, user 2026-12-15: any public
// client, on any platform and version. Identical metadata names one provider client (its id is the metadata's
// digest), so retries and every install of the same app share it. Only the client's own metadata reaches the
// provider; scope, audience, lifespans and consent come from the template. Without the template row registration is
// closed.
func (s *OIDCProvider) Register(ctx context.Context, m *ClientRegistration) (*RegisteredClient, error) {
	tpl, err := s.Clients.OIDCClient(ctx, MatrixClientTemplate)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, fmt.Errorf("%w: registration is closed", ErrNotAdmitted)
	} else if err != nil {
		return nil, err
	}
	if why := m.refusal(&tpl.Client); why != "" {
		return nil, fmt.Errorf("%w: %s", ErrNotAdmitted, why)
	}
	want := tpl.Client
	want.ClientID, want.ClientName, want.RedirectURIs = m.clientID(), m.ClientName, m.RedirectURIs
	want.GrantTypes, want.ResponseTypes = m.GrantTypes, m.ResponseTypes
	want.ClientURI, want.LogoURI, want.TosURI, want.PolicyURI = m.ClientURI, m.LogoURI, m.TosURI, m.PolicyURI
	want.Metadata = map[string]any{oidcPolicyKey: tpl.PolicyRef}
	switch _, err := s.registeredClient(ctx, OAuthClientID(want.ClientID)); {
	case err == nil:
		return &RegisteredClient{ClientID: want.ClientID, ClientRegistration: *m}, nil
	case !errors.Is(err, domain.ErrNotFound):
		return nil, err
	}
	if _, err := s.Hydra.CreateClient(ctx, &want); err != nil {
		// Hydra answers 409 to a concurrent or retried create, and a lost reply may still have created it.
		if _, again := s.registeredClient(ctx, OAuthClientID(want.ClientID)); again != nil {
			return nil, errors.Join(err, again)
		}
	}
	s.Logger.Info("oidc client registered", zap.String("clientID", want.ClientID), zap.String("clientName", m.ClientName))
	return &RegisteredClient{ClientID: want.ClientID, ClientRegistration: *m}, nil
}

// refusal keeps only what stops a real harm: every URI parses as an absolute URI without credentials, redirects carry
// no fragment (RFC 6749 §3.1.2), and the client is public (no secret is ever issued; Hydra enforces PKCE for public
// clients). Grant and response types are the ones the template supports; absent ones default to the authorization
// code flow (RFC 7591 §2). Redirect hosts, schemes and client names are not judged.
func (m *ClientRegistration) refusal(tpl *HydraClient) string {
	if len(m.GrantTypes) == 0 {
		m.GrantTypes = []string{"authorization_code"}
	}
	if len(m.ResponseTypes) == 0 {
		m.ResponseTypes = []string{"code"}
	}
	if m.TokenEndpointAuthMethod == "" {
		m.TokenEndpointAuthMethod = "none"
	}
	switch {
	case m.TokenEndpointAuthMethod != "none":
		return "only public clients: token_endpoint_auth_method must be none"
	case !slices.Contains(m.GrantTypes, "authorization_code") || !subset(m.GrantTypes, tpl.GrantTypes) ||
		!subset(m.ResponseTypes, tpl.ResponseTypes):
		return "unsupported grant_types or response_types"
	case len(m.RedirectURIs) == 0:
		return "redirect_uris required"
	}
	for _, raw := range m.RedirectURIs {
		if u, ok := absoluteURI(raw); !ok || u.Fragment != "" {
			return "invalid redirect_uri " + raw
		}
	}
	for name, raw := range map[string]string{"client_uri": m.ClientURI, "logo_uri": m.LogoURI, "tos_uri": m.TosURI, "policy_uri": m.PolicyURI} {
		if _, ok := absoluteURI(raw); raw != "" && !ok {
			return "invalid " + name
		}
	}
	return ""
}

func absoluteURI(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	return u, err == nil && u.Scheme != "" && u.User == nil
}

// clientID is the digest of the normalised metadata: the same app registering again gets the same client.
func (m *ClientRegistration) clientID() string {
	n := *m
	n.RedirectURIs, n.GrantTypes, n.ResponseTypes = slices.Sorted(slices.Values(m.RedirectURIs)),
		slices.Sorted(slices.Values(m.GrantTypes)), slices.Sorted(slices.Values(m.ResponseTypes))
	raw, _ := json.Marshal(n)
	sum := sha256.Sum256(raw)
	return "matrix-" + hex.EncodeToString(sum[:16])
}

// registeredClient resolves a core-managed provider client that has no declared row: a registered client, or one a
// removed per-app broker row once declared (element-x-android, element-web-hosted), so live grants
// survive their rows. The template's rule applies when the client still carries core's policy marker, the template's
// scope and audience, no secret and only template grants. Provider clients are immutable here, so a resolved client is
// remembered in a bounded cache; a refresh rechecks the provider.
func (s *OIDCProvider) registeredClient(ctx context.Context, clientID OAuthClientID) (*OIDCClientRow, error) {
	if clientID == "" || clientID == MatrixClientTemplate {
		return nil, domain.ErrNotFound
	}
	if row, ok := s.registeredCache().Get(clientID); ok {
		return row, nil
	}
	got, err := s.Hydra.Client(ctx, string(clientID))
	if err != nil {
		return nil, err
	}
	// A client without core's policy marker is not core's (a Hydra-managed client); the template is not read for it.
	ref, _ := got.Metadata[oidcPolicyKey].(string)
	if OAuthClientID(got.ClientID) != clientID || ref == "" {
		return nil, domain.ErrNotFound
	}
	tpl, err := s.Clients.OIDCClient(ctx, MatrixClientTemplate)
	if err != nil {
		return nil, err
	}
	if got.Scope != tpl.Client.Scope || !sameSet(got.Audience, tpl.Client.Audience) ||
		got.TokenEndpointAuthMethod != "none" || !subset(got.GrantTypes, tpl.Client.GrantTypes) {
		return nil, domain.ErrNotFound
	}
	row := *tpl
	row.PolicyRef, row.Client, row.ConsentPage = ref, *got, true
	s.registeredCache().Add(clientID, &row)
	return &row, nil
}

// registeredClientCacheSize bounds the resolved-client cache: anonymous registrations must not grow core's memory
// without end. An evicted client is only fetched from the provider again on its next use; no flow stops. At about
// 2 KB per resolved row, 4096 rows hold about 8 MB.
const registeredClientCacheSize = 4096

func (s *OIDCProvider) registeredCache() *lru.Cache[OAuthClientID, *OIDCClientRow] {
	s.registeredOnce.Do(func() {
		s.registered, _ = lru.New[OAuthClientID, *OIDCClientRow](registeredClientCacheSize) // errors only for size <= 0
	})
	return s.registered
}

// EnsureProvisioned creates every declared non-broker client that is absent; core is the one provisioner
// (DESIGN-A 3). A provider client that differs from its declaration fails closed — it is never adopted.
func (s *OIDCProvider) EnsureProvisioned(ctx context.Context) error {
	rows, err := s.Clients.OIDCClients(ctx)
	if err != nil {
		return err
	}
	for i := range rows {
		if rows[i].Broker {
			continue
		}
		if _, err := s.ensure(ctx, &rows[i]); err != nil {
			return fmt.Errorf("provision %s: %w", rows[i].Client.ClientID, err)
		}
	}
	return nil
}

// ensure resolves the row's fixed client id first and creates it only when absent; a conflict or an unknown
// create outcome is settled by reading that id again and comparing (probe §2: Hydra answers 409 to both an
// identical and a mismatched repeat).
func (s *OIDCProvider) ensure(ctx context.Context, row *OIDCClientRow) (*HydraClient, error) {
	got, err := s.Hydra.Client(ctx, row.Client.ClientID)
	if errors.Is(err, domain.ErrNotFound) {
		want := row.Client
		want.Metadata = map[string]any{oidcPolicyKey: row.PolicyRef}
		created, cerr := s.Hydra.CreateClient(ctx, &want)
		if cerr == nil {
			s.Logger.Info("oidc client provisioned", zap.String("clientID", created.ClientID))
			return created, nil
		}
		got, err = s.Hydra.Client(ctx, row.Client.ClientID)
	}
	if err != nil {
		return nil, err
	}
	if !sameClient(row, got) {
		return nil, fmt.Errorf("provider client %s differs from its declaration: %w", row.Client.ClientID, domain.ErrConflict)
	}
	return got, nil
}

// HydraHookRequest is the v26.2.0 token-hook payload (probe §6): request.* (the stored grant is populated on
// refresh only), session.extra (consent-time access-token claims), session.id_token.subject.
type HydraHookRequest struct {
	Session struct {
		Extra   HydraClaims `json:"extra"`
		IDToken struct {
			Subject uuid.UUID `json:"subject"`
		} `json:"id_token"`
	} `json:"session"`
	Request struct {
		ClientID        string   `json:"client_id"`
		GrantTypes      []string `json:"grant_types"`
		RequestedScopes []string `json:"requested_scopes"`
		GrantedScopes   []string `json:"granted_scopes"`
		GrantedAudience []string `json:"granted_audience"`
	} `json:"request"`
}

type HydraClaims map[string]any

func (c *HydraClaims) UnmarshalJSON(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	claims := make(HydraClaims, len(fields))
	for name, value := range fields {
		switch name {
		case ClaimActorID:
			var id uuid.UUID
			if err := json.Unmarshal(value, &id); err != nil {
				return err
			}
			claims[name] = id
		case ClaimAuthenticatedAt:
			var seconds int64
			if err := json.Unmarshal(value, &seconds); err != nil {
				return err
			}
			claims[name] = seconds
		default:
			var v any
			if err := json.Unmarshal(value, &v); err != nil {
				return err
			}
			claims[name] = v
		}
	}
	*c = claims
	return nil
}

// ErrTokenDenied is a token-hook denial (403): Hydra refuses the exchange without rotating the refresh token
// (probe §6).
var ErrTokenDenied = errors.New("token exchange denied")

// Hook rechecks device bindings at code exchange and refresh. Refresh also rechecks client provenance
// and the stored grant, and admits the actor of every client with an actor claim or a device.
func (s *OIDCProvider) Hook(ctx context.Context, in *HydraHookRequest) (*HydraSessionIn, error) {
	row, err := s.row(ctx, in.Request.ClientID)
	if errors.Is(err, domain.ErrNotFound) {
		return s.hydraManagedHook(ctx, in)
	} else if err != nil {
		return nil, err
	}
	if s.deviceClientUnavailable(row) {
		return nil, fmt.Errorf("device client unavailable: %w", ErrTokenDenied)
	}
	if slices.Contains(in.Request.GrantTypes, "refresh_token") {
		return s.refreshGrant(ctx, row, in)
	}
	if row.Consent.DevicePrefix != "" {
		if err := s.promoteExchanged(ctx, row, in); err != nil {
			return nil, err
		}
	}
	if !slices.Contains(row.Claims, ClaimActorID) {
		return nil, nil
	}
	actor, _ := in.Session.Extra[ClaimActorID].(uuid.UUID)
	return nil, s.admitTokenGrant(ctx, in, actor)
}

func (s *OIDCProvider) linkedTokenActor(ctx context.Context, sub uuid.UUID) (uuid.UUID, error) {
	if sub == uuid.Nil {
		return uuid.Nil, fmt.Errorf("hook without a subject: %w", ErrTokenDenied)
	}
	if s.Identity == nil {
		return uuid.Nil, fmt.Errorf("identity binding unavailable: %w", ErrTokenDenied)
	}
	actor, err := s.Identity.Linked(ctx, sub)
	if errors.Is(err, domain.ErrNotFound) {
		return uuid.Nil, fmt.Errorf("subject no longer linked to an actor: %w", ErrTokenDenied)
	}
	return actor, err
}

func (s *OIDCProvider) refreshGrant(ctx context.Context, row *OIDCClientRow, in *HydraHookRequest) (*HydraSessionIn, error) {
	actorClaim := slices.Contains(row.Claims, ClaimActorID)
	if err := s.recheck(ctx, row, in); err != nil || (!actorClaim && row.Consent.DevicePrefix == "") {
		return nil, err
	}
	actor, err := s.admitLinkedGrant(ctx, in)
	if err != nil || !actorClaim {
		return nil, err
	}
	if in.Session.Extra[ClaimActorID] == actor {
		return nil, nil
	}
	claims := map[string]any{}
	for _, c := range row.Claims {
		if v, ok := in.Session.Extra[c]; ok {
			claims[c] = v
		}
	}
	if slices.Contains(row.Claims, ClaimEmail) {
		subject := in.Session.IDToken.Subject
		idn, err := s.Identities.Identity(ctx, subject)
		if err != nil {
			return nil, err
		}
		legacyProfileClaims(claims, subject, idn)
	}
	claims[ClaimActorID] = actor
	if proof, ok := in.Session.Extra[ClaimAuthenticatedAt]; ok {
		claims[ClaimAuthenticatedAt] = proof
	}
	acr, _ := in.Session.Extra[ClaimACR].(string)
	session := tokenClaims(claims, acr, nil, 0)
	return &session, nil
}

// admitTokenGrant admits the actor a grant names: only the token subject's linked actor, admitted at the grant's sign-in.
func (s *OIDCProvider) admitTokenGrant(ctx context.Context, in *HydraHookRequest, actor uuid.UUID) error {
	linked, err := s.admitLinkedGrant(ctx, in)
	if err == nil && linked != actor {
		err = fmt.Errorf("token grant names an actor the subject is not linked to: %w", ErrTokenDenied)
	}
	return err
}

// admitLinkedGrant admits the token subject's linked actor with the grant's sign-in instant, in the statement that finds
// it, and returns it. A subject linked to no actor, or a grant without one, is denied with domain.ErrNotFound.
func (s *OIDCProvider) admitLinkedGrant(ctx context.Context, in *HydraHookRequest) (uuid.UUID, error) {
	if in.Session.IDToken.Subject == uuid.Nil {
		return uuid.Nil, fmt.Errorf("hook without a subject: %w: %w", ErrTokenDenied, domain.ErrNotFound)
	}
	if s.Admission == nil {
		return uuid.Nil, fmt.Errorf("identity binding unavailable: %w", ErrTokenDenied)
	}
	seconds, _ := in.Session.Extra[ClaimAuthenticatedAt].(int64)
	linked, admitted, err := s.admitLinked(ctx, in.Session.IDToken.Subject, seconds)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return uuid.Nil, fmt.Errorf("subject no longer linked to an actor: %w: %w", ErrTokenDenied, err)
	case err == nil && !admitted:
		return uuid.Nil, fmt.Errorf("token grant requires new authentication: %w", ErrTokenDenied)
	}
	return linked.Actor, err
}

// recheck applies the declared rule to a refresh: the provider client still carries core's provenance and
// declaration, and the stored grant is still one the rule would give.
func (s *OIDCProvider) recheck(ctx context.Context, row *OIDCClientRow, in *HydraHookRequest) error {
	got, err := s.Hydra.Client(ctx, row.Client.ClientID)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && !sameClient(row, got)) {
		return fmt.Errorf("client %s differs from its declaration: %w", row.Client.ClientID, ErrTokenDenied)
	} else if err != nil {
		return err
	}
	if !row.Consent.permits(in.Request.GrantedScopes) || !subset(in.Request.GrantedAudience, row.Client.Audience) {
		return fmt.Errorf("stored grant outside the declared rule: %w", ErrTokenDenied)
	}
	return nil
}
