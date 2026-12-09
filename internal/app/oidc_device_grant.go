package app

import (
	"context"

	"github.com/google/uuid"
)

// The OIDC provider and message writers share the durable Matrix device grant (core/matrix_device).

// DeviceGrantRef identifies a device's provider grant by its client and consent request.
type DeviceGrantRef struct {
	ClientID         string    `json:"client_id"`
	ConsentRequestID uuid.UUID `json:"consent_request_id"`
}

type DeviceGrantState string

const (
	DeviceGrantClaiming DeviceGrantState = "claiming"
	DeviceGrantLive     DeviceGrantState = "live"
	DeviceGrantRevoked  DeviceGrantState = "revoked"
)

// DeviceGrant is the durable core/matrix_device binding of one (effective actor, device): its single immutable grant
// family, the requester who consented, the provider subject and the lifecycle state (claiming, live, then terminal
// revoked).
type DeviceGrant struct {
	DeviceGrantRef
	RequesterID uuid.UUID
	EffectiveID uuid.UUID
	Subject     uuid.UUID
	DeviceID    string
	State       DeviceGrantState
}

// DeviceGrants is the canonical read of the core/matrix_device rows; a device without one is domain.ErrNotFound.
type DeviceGrants interface {
	DeviceGrant(ctx context.Context, effectiveID uuid.UUID, deviceID string) (*DeviceGrant, error)
}
