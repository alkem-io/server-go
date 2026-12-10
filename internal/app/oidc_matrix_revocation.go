package app

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

// MatrixRevocationGrant identifies the durable device before Hydra discards the
// token's family claim. A nil grant leaves the ordinary issuer request alone.
func (s *OIDCProvider) MatrixRevocationGrant(ctx context.Context, clientID, token string) (*DeviceGrant, error) {
	row, err := s.row(ctx, clientID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if row.Consent.DevicePrefix == "" || row.Client.TokenEndpointAuthMethod != "none" {
		return nil, nil
	}
	in, err := s.Hydra.Introspect(ctx, token)
	if err != nil {
		return nil, err
	}
	if !in.Active || in.ClientID != clientID ||
		(in.TokenUse != "access_token" && in.TokenUse != "refresh_token") {
		return nil, nil
	}
	return s.revocableMatrixGrant(ctx, in, row)
}

func (s *OIDCProvider) revocableMatrixGrant(ctx context.Context, in *HydraIntrospection, row *OIDCClientRow) (*DeviceGrant, error) {
	principal, err := s.devicePrincipal(ctx, in, row)
	if errors.Is(err, ErrUnauthenticated) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	actor := ActorContext{Requester: principal.RequesterID, Effective: principal.EffectiveID, KratosID: principal.Subject}
	grant, err := OwnedMatrixDeviceGrant(WithActor(ctx, actor), s.Devices, principal.DeviceID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if grant.State != DeviceGrantLive || !s.sameFamily(*grant, in) {
		return nil, nil
	}
	return grant, nil
}

const MatrixRevocationKind = "identity.matrix_device.revoke.v1"
const MatrixRevocationHandler = "matrix-device-revocation"

type matrixRevocation struct {
	DeviceID string    `json:"device_id"`
	ClientID string    `json:"client_id"`
	Family   uuid.UUID `json:"consent_request_id"`
	Subject  uuid.UUID `json:"provider_subject"`
}

// CompleteMatrixRevocation records the admitted intent before the token can
// disappear. The retry carries only the durable grant coordinates.
func (s *OIDCProvider) CompleteMatrixRevocation(ctx context.Context, store Transactor, grant DeviceGrant) error {
	actor := ActorContext{Requester: grant.RequesterID, Effective: grant.EffectiveID, KratosID: grant.Subject}
	ctx = WithActor(ctx, actor)
	intent := matrixRevocation{DeviceID: grant.DeviceID, ClientID: grant.ClientID, Family: grant.ConsentRequestID, Subject: grant.Subject}
	raw, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	err = store.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: MatrixRevocationKind, AggregateID: grant.EffectiveID, Payload: raw}})
	})
	if err != nil {
		return err
	}
	return s.finishMatrixRevocation(ctx, grant)
}

func (s *OIDCProvider) Handle(ctx context.Context, event OutboxMessage) error {
	var intent matrixRevocation
	if event.Kind != MatrixRevocationKind || json.Unmarshal(event.Payload, &intent) != nil ||
		intent.Subject == uuid.Nil || intent.Family == uuid.Nil || intent.DeviceID == "" ||
		intent.ClientID == "" || event.AggregateID == uuid.Nil {
		return domain.ErrInvalid
	}
	actor := ActorContext{Requester: event.AggregateID, Effective: event.AggregateID, KratosID: intent.Subject}
	ctx = WithActor(ctx, actor)
	grant, err := OwnedMatrixDeviceGrant(ctx, s.Devices, intent.DeviceID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if grant.State != DeviceGrantLive || grant.ConsentRequestID != intent.Family || grant.ClientID != intent.ClientID {
		return nil
	}
	return s.finishMatrixRevocation(ctx, *grant)
}

func (s *OIDCProvider) finishMatrixRevocation(ctx context.Context, grant DeviceGrant) error {
	confirmed, err := s.RevokeDeviceGrant(ctx, grant, "")
	if err != nil {
		return err
	}
	if !confirmed {
		return domain.ErrUnavailable
	}
	return nil
}
