package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
)

type MatrixDeviceDirectory interface {
	LiveMatrixDeviceIDs(context.Context) ([]string, error)
}

// MatrixDeviceBrowserSession resolves the live Kratos identity through the same
// binding and actor admission as the platform browser session.
func (s *OIDCProvider) MatrixDeviceBrowserSession(ctx context.Context, cookies string,
	resolve func(context.Context, uuid.UUID, uuid.UUID) (ActorContext, error),
	ways func(context.Context, uuid.UUID) (int, error),
) (context.Context, *identity.Session, error) {
	browser, err := s.Sessions.Session(ctx, cookies)
	if err != nil {
		return nil, nil, err
	}
	if browser == nil || browser.IdentityID == uuid.Nil || browser.AuthenticatedAt.IsZero() {
		return nil, nil, ErrUnauthenticated
	}
	linked, err := s.Identity.Linked(ctx, browser.IdentityID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil, ErrUnauthenticated
	}
	if err != nil {
		return nil, nil, err
	}
	proof := SessionInfo{Authenticated: true, AuthenticatedAt: &browser.AuthenticatedAt,
		IssuedAt: &browser.AuthenticatedAt, FirstPartyAuthAt: &browser.AuthenticatedAt, AuthMethods: browser.Methods,
		AAL2: browser.Assurance == "aal2"}
	if proof.AAL2 {
		count, err := ways(ctx, browser.IdentityID)
		if err != nil {
			return nil, nil, fmt.Errorf("count browser second-factor methods: %w", err)
		}
		proof.SecondFactorWays = &count
	}
	actor, err := resolve(WithActor(ctx, ActorContext{Requester: linked, Effective: linked, Authentication: proof}), linked, browser.IdentityID)
	if err != nil {
		return nil, nil, err
	}
	actor.Authentication = proof
	return WithActor(ctx, actor), browser, nil
}

func OwnedMatrixDeviceGrant(ctx context.Context, reader DeviceGrants, deviceID string) (*DeviceGrant, error) {
	actor := ActorFrom(ctx)
	grant, err := reader.DeviceGrant(ctx, actor.Effective, deviceID)
	if err != nil {
		return nil, err
	}
	if grant == nil || grant.DeviceID != deviceID || grant.EffectiveID != actor.Effective ||
		grant.Subject != actor.KratosID || grant.RequesterID != actor.Requester ||
		(grant.State != DeviceGrantLive && grant.State != DeviceGrantRevoked) {
		return nil, domain.ErrNotFound
	}
	return grant, nil
}

func (s *OIDCProvider) RevokeOwnedMatrixDevice(ctx context.Context, deviceID string) error {
	grant, err := OwnedMatrixDeviceGrant(ctx, s.Devices, deviceID)
	if err != nil || grant.State == DeviceGrantRevoked {
		return err
	}
	confirmed, err := s.RevokeDeviceGrant(ctx, *grant, "")
	if err != nil {
		return err
	}
	if !confirmed {
		return domain.ErrUnavailable
	}
	return nil
}
