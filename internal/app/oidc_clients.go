package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
)

// ClientRegistration is the only registration metadata a caller may submit (RFC 7591 subset); the adapter refuses
// any other field before a provider call (D4 §2).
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

// RegisteredClient is the broker's answer: the admitted metadata and the declared row's fixed client id.
type RegisteredClient struct {
	ClientID string `json:"client_id"`
	ClientRegistration
}

// Register admits a registration whose metadata exactly matches one declared broker row and returns that row's
// fixed client: identical requests (also concurrent or retried) yield one provider client (D4 §2, 977dc4e).
func (s *OIDCProvider) Register(ctx context.Context, m *ClientRegistration) (*RegisteredClient, error) {
	rows, err := s.Clients.OIDCClients(ctx)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].Broker && rows[i].admits(m) {
			hc, err := s.ensure(ctx, &rows[i])
			if err != nil {
				return nil, err
			}
			return &RegisteredClient{ClientID: hc.ClientID, ClientRegistration: *m}, nil
		}
	}
	return nil, ErrNotAdmitted
}

func (r *OIDCClientRow) admits(m *ClientRegistration) bool {
	c := r.Client
	return m.ClientName == c.ClientName && m.ApplicationType == r.ApplicationType &&
		m.TokenEndpointAuthMethod == c.TokenEndpointAuthMethod && sameSet(m.RedirectURIs, c.RedirectURIs) &&
		sameSet(m.ResponseTypes, c.ResponseTypes) && sameSet(m.GrantTypes, c.GrantTypes) &&
		m.ClientURI == c.ClientURI && m.LogoURI == c.LogoURI && m.TosURI == c.TosURI && m.PolicyURI == c.PolicyURI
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
// and the stored grant, and clients with an actor claim retain their authentication checks.
func (s *OIDCProvider) Hook(ctx context.Context, in *HydraHookRequest) (*HydraSessionIn, error) {
	row, err := s.row(ctx, in.Request.ClientID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, fmt.Errorf("client %q not declared: %w", in.Request.ClientID, ErrTokenDenied)
	} else if err != nil {
		return nil, err
	}
	if s.deviceClientUnavailable(row) {
		return nil, fmt.Errorf("device client unavailable: %w", ErrTokenDenied)
	}
	if slices.Contains(in.Request.GrantTypes, "refresh_token") {
		return s.refreshGrant(ctx, row, in)
	}
	if !slices.Contains(row.Claims, ClaimActorID) {
		if row.Consent.DevicePrefix != "" {
			_, err = s.linkedTokenActor(ctx, in.Session.IDToken.Subject)
		}
		return nil, err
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
	actor, err := s.linkedTokenActor(ctx, in.Session.IDToken.Subject)
	if err != nil || !actorClaim {
		return nil, err
	}
	if err := s.admitTokenGrant(ctx, in, actor); err != nil {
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
	session := tokenClaims(claims, acr, nil)
	return &session, nil
}

func (s *OIDCProvider) admitTokenGrant(ctx context.Context, in *HydraHookRequest, actor uuid.UUID) error {
	subject := in.Session.IDToken.Subject
	if actor == uuid.Nil || subject == uuid.Nil {
		return fmt.Errorf("token grant identity missing: %w", ErrTokenDenied)
	}
	seconds, _ := in.Session.Extra[ClaimAuthenticatedAt].(int64)
	err := s.admitProviderAuthentication(ctx, actor, subject, seconds, OAuthClientID(in.Request.ClientID))
	if errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("token grant requires new authentication: %w", ErrTokenDenied)
	}
	return err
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
