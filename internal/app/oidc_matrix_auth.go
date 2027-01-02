package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
)

// Provider side of the Matrix strict-auth and device-fence port. The matrixclient
// middleware maps the results and owns the fence sequence; nothing here writes the carrier.

// HydraIntrospection is the subset of Hydra's admin introspection core reads.
type HydraIntrospection struct {
	Active  bool      `json:"active"`
	Subject uuid.UUID `json:"sub"`
	Ext     struct {
		ConsentRequestID uuid.UUID `json:"consent_request_id"`
		AuthenticatedAt  int64     `json:"alkemio_authenticated_at"`
	} `json:"ext"`
	ClientID string `json:"client_id"`
	Scope    string `json:"scope"`
	TokenUse string `json:"token_use"`
	Exp      int64  `json:"exp"`
}

// MatrixPrincipal is a verified Matrix caller: the requester/effective pair, the one device bound into the token's grant, the
// declared client that holds it, the authenticated requester's provider subject, the grant family's consent request id and
// the sign-in instant in Unix seconds, zero when the grant carries none.
type MatrixPrincipal struct {
	RequesterID      uuid.UUID
	EffectiveID      uuid.UUID
	DeviceID         string
	ClientID         string
	Subject          uuid.UUID
	ConsentRequestID uuid.UUID
	AuthenticatedAt  int64
	ExpiresAt        int64 // the access token's expiry in Unix seconds, zero when the provider names none
}

// DeviceGrantWriter is the provider's side of core/matrix_device: claim at consent before the provider accepts,
// promote at the authorization-code exchange, and mark revoked once a revocation is confirmed. The declared SQL lifecycle guard admits every change; a
// device bound to another family is domain.ErrConflict.
type DeviceGrantWriter interface {
	DeviceGrants
	ClaimingDeviceGrants(ctx context.Context, subject uuid.UUID, clientID string) ([]DeviceGrant, error)
	ClaimDeviceGrant(ctx context.Context, g DeviceGrant) (DeviceGrantState, error)
	PromoteDeviceGrant(ctx context.Context, g DeviceGrant) error
	MarkDeviceGrantRevoked(ctx context.Context, g DeviceGrant) error
}

// ErrUnauthenticated is a token that is not a live device grant of a declared Matrix client for a linked actor (401).
var ErrUnauthenticated = errors.New("token is not a live Matrix device grant")

// ErrNotThisDevice is a presented token of another actor or device; nothing is revoked.
var ErrNotThisDevice = errors.New("token does not belong to this device")

// Authenticate verifies a Matrix bearer on every request, with no cache. Any other error is a provider failure (503).
func (s *OIDCProvider) Authenticate(ctx context.Context, token string) (*MatrixPrincipal, error) {
	in, err := s.Hydra.Introspect(ctx, token)
	if err != nil {
		return nil, err
	}
	return s.principal(ctx, in)
}

// RevokeDeviceGrant ends one device's grant family by its consent request id ALONE on every path (on
// Hydra v26.2.0 the delete is unscoped, so the durable grant is the scope). A live presented token
// must be of exactly this family, else nothing is deleted; it confirms once it introspects inactive. With the
// presented token inactive or absent, the delete confirms once the grant's provider subject no longer lists the
// family. Neither an inactive introspection nor an accepted delete confirms by itself. A confirmed revocation marks
// the device's row revoked, terminally.
func (s *OIDCProvider) RevokeDeviceGrant(ctx context.Context, grant DeviceGrant, token string) (bool, error) {
	live := false
	if token != "" {
		in, err := s.Hydra.Introspect(ctx, token)
		if err != nil {
			return false, fmt.Errorf("revoke device %s: %w", grant.DeviceID, err)
		}
		if live = in.Active; live && !s.sameFamily(grant, in) {
			return false, fmt.Errorf("revoke device %s: %w", grant.DeviceID, ErrNotThisDevice)
		}
	}
	if err := s.Hydra.DeleteConsentSession(ctx, grant.ConsentRequestID); err != nil && !errors.Is(err, domain.ErrNotFound) {
		return false, fmt.Errorf("revoke device %s: %w", grant.DeviceID, err)
	}
	confirmed, err := s.revocationConfirmed(ctx, grant, token, live)
	if err != nil || !confirmed {
		return false, err
	}
	if err := s.Devices.MarkDeviceGrantRevoked(ctx, grant); err != nil {
		return false, fmt.Errorf("revoke device %s: %w", grant.DeviceID, err)
	}
	return true, nil
}

// revocationConfirmed: a token that was live must now introspect inactive; otherwise the grant's provider subject must
// no longer list the family on any page.
func (s *OIDCProvider) revocationConfirmed(ctx context.Context, grant DeviceGrant, token string, live bool) (bool, error) {
	if live {
		in, err := s.Hydra.Introspect(ctx, token)
		if err != nil {
			return false, fmt.Errorf("revoke device %s: %w", grant.DeviceID, err)
		}
		return !in.Active, nil
	}
	ids, err := s.Hydra.ConsentSessions(ctx, grant.Subject)
	if err != nil {
		return false, fmt.Errorf("revoke device %s: %w", grant.DeviceID, err)
	}
	return !slices.Contains(ids, grant.ConsentRequestID), nil
}

// sameFamily checks a live presented token against the durable grant: the grant ref is the contract, since the
// consent request id names the immutable family; the provider subject must agree as an invariant, a mismatch being a
// stamping defect. The device and actor are the row's, never re-derived from the token.
func (s *OIDCProvider) sameFamily(grant DeviceGrant, in *HydraIntrospection) bool {
	if (DeviceGrantRef{ClientID: in.ClientID, ConsentRequestID: in.Ext.ConsentRequestID}) != grant.DeviceGrantRef {
		return false
	}
	if in.Subject != grant.Subject {
		s.Logger.Error("device grant stamping defect: the family's provider subject differs from its binding",
			zap.String("deviceID", grant.DeviceID), zap.Stringer("consentRequestID", grant.ConsentRequestID))
		return false
	}
	return true
}

// principal maps a live introspection to the verified caller: an access token of a declared device-bound client whose
// grant carries exactly one device, for a linked actor.
func (s *OIDCProvider) principal(ctx context.Context, in *HydraIntrospection) (*MatrixPrincipal, error) {
	if !in.Active || in.TokenUse != "access_token" {
		return nil, ErrUnauthenticated
	}
	row, err := s.row(ctx, in.ClientID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, ErrUnauthenticated
	} else if err != nil {
		return nil, err
	}
	return s.devicePrincipal(ctx, in, row)
}

func (s *OIDCProvider) devicePrincipal(ctx context.Context, in *HydraIntrospection, row *OIDCClientRow) (*MatrixPrincipal, error) {
	device, ok := row.Consent.device(strings.Fields(in.Scope))
	if !ok || in.Ext.ConsentRequestID == uuid.Nil {
		return nil, ErrUnauthenticated
	}
	actor, err := s.Identity.Linked(ctx, in.Subject)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, ErrUnauthenticated
	} else if err != nil {
		return nil, err
	}
	return &MatrixPrincipal{RequesterID: actor, EffectiveID: actor, DeviceID: device, ClientID: in.ClientID, Subject: in.Subject,
		ConsentRequestID: in.Ext.ConsentRequestID, AuthenticatedAt: in.Ext.AuthenticatedAt, ExpiresAt: in.Exp}, nil
}

// device returns the one device a device-bound grant carries, when the granted set is exactly one this rule gives.
func (r ConsentRule) device(granted []string) (string, bool) {
	i := slices.IndexFunc(granted, func(sc string) bool { return r.DevicePrefix != "" && strings.HasPrefix(sc, r.DevicePrefix) })
	if i < 0 || !r.permits(granted) {
		return "", false
	}
	return strings.TrimPrefix(granted[i], r.DevicePrefix), true
}
