package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

const alkemioOIDCScope = "alkemio"

// Hydra's private registry is the authority for deployment-managed clients.
// An old Core-managed registration cannot take this path after its policy is removed.
func (s *OIDCProvider) hydraManagedClient(ctx context.Context, id OAuthClientID) error {
	if id == "" {
		return domain.ErrNotFound
	}
	client, err := s.Hydra.Client(ctx, string(id))
	if err != nil {
		return err
	}
	if client == nil || OAuthClientID(client.ClientID) != id {
		return domain.ErrNotFound
	}
	if _, coreManaged := client.Metadata[oidcPolicyKey]; coreManaged {
		return domain.ErrConflict
	}
	return nil
}

// The deployed oidc-service's consent mirrors Hydra's validated scopes and audience.
func (s *OIDCProvider) hydraManagedConsent(ctx context.Context, challenge string, req *HydraConsentRequest,
	reject func(context.Context, string) (string, error)) (string, error) {
	if err := s.hydraManagedClient(ctx, OAuthClientID(req.Client.ClientID)); errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrConflict) {
		return reject(ctx, "client registration is unavailable")
	} else if err != nil {
		return "", err
	}
	var actor uuid.UUID
	if slices.Contains(req.RequestedScope, alkemioOIDCScope) {
		var err error
		actor, err = s.linkedTokenActor(ctx, req.Subject)
		if errors.Is(err, ErrTokenDenied) {
			return reject(ctx, "subject has no linked actor")
		} else if err != nil {
			return "", err
		}
	}
	session, err := s.hydraManagedClaims(ctx, req.Subject, actor, req.Context.AuthenticatedAt, req.ACR)
	if errors.Is(err, domain.ErrNotFound) {
		return reject(ctx, "subject has no identity")
	} else if err != nil {
		return "", err
	}
	return s.Hydra.AcceptConsent(ctx, challenge, HydraConsentAccept{
		GrantScope: req.RequestedScope, GrantAudience: req.RequestedAudience,
		Remember: true, RememberFor: rememberFor, Session: *session,
	})
}

func (s *OIDCProvider) hydraManagedClaims(ctx context.Context, subject, actor uuid.UUID, seconds int64, acr string) (*HydraSessionIn, error) {
	idn, err := s.Identities.Identity(ctx, subject)
	if err != nil {
		return nil, err
	}
	id := map[string]any{ClaimEmail: idn.Email}
	legacyProfileClaims(id, subject, idn)
	if idn.FirstName != "" {
		id[ClaimGivenName] = idn.FirstName
	}
	if idn.LastName != "" {
		id[ClaimFamilyName] = idn.LastName
	}
	if actor != uuid.Nil {
		id[ClaimActorID] = actor
	}
	access := maps.Clone(id)
	delete(id, claimIdentityID)
	delete(access, claimAcceptedTerms)
	id[ClaimEmailVerified] = idn.EmailVerified
	if len(idn.Traits) != 0 {
		access["traits"] = idn.Traits
	}
	if acr != "" {
		access[ClaimACR] = acr
	}
	if seconds > 0 {
		access[ClaimAuthenticatedAt] = seconds
	}
	return &HydraSessionIn{IDToken: id, AccessToken: access}, nil
}

// A successful empty hook response keeps Hydra's consent-time claims. Refresh
// resolves the live binding only for grants carrying the Alkemio scope; every
// grant of a linked subject is admitted.
func (s *OIDCProvider) hydraManagedHook(ctx context.Context, in *HydraHookRequest) (*HydraSessionIn, error) {
	id := OAuthClientID(in.Request.ClientID)
	if err := s.hydraManagedClient(ctx, id); errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrConflict) {
		return nil, fmt.Errorf("client %q unavailable: %w", id, ErrTokenDenied)
	} else if err != nil {
		return nil, err
	}
	actor, _ := in.Session.Extra[ClaimActorID].(uuid.UUID)
	if !slices.Contains(in.Request.GrantedScopes, alkemioOIDCScope) {
		// An identity-only grant names no actor; its linked subject is still admitted, so a support reset ends it.
		if s.Identity == nil {
			return nil, fmt.Errorf("identity binding unavailable: %w", ErrTokenDenied)
		}
		linked, err := s.Identity.Linked(ctx, in.Session.IDToken.Subject)
		if errors.Is(err, domain.ErrNotFound) {
			if !slices.Contains(in.Request.GrantTypes, "refresh_token") && actor != uuid.Nil {
				return nil, s.admitTokenGrant(ctx, in, actor) // an exchange that carries an actor is admitted for it
			}
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		return nil, s.admitTokenGrant(ctx, in, linked)
	}
	linked, err := s.linkedTokenActor(ctx, in.Session.IDToken.Subject)
	if err != nil {
		return nil, err
	}
	if err := s.admitTokenGrant(ctx, in, linked); err != nil || linked == actor {
		return nil, err
	}
	seconds, _ := in.Session.Extra[ClaimAuthenticatedAt].(int64)
	acr, _ := in.Session.Extra[ClaimACR].(string)
	return s.hydraManagedClaims(ctx, in.Session.IDToken.Subject, linked, seconds, acr)
}
