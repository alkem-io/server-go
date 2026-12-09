package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *BoundStore) SetMessageIdentity(ctx context.Context) error {
	identity, ok := app.MessageIdentityFrom(ctx)
	if !ok {
		return fmt.Errorf("unbound message identity")
	}
	actor := app.ActorFrom(ctx)
	params := sqlc.SetMessageIdentityParams{
		Actor: actor.Effective, Requester: actor.Requester,
		Device: identity.DeviceID, Transport: string(identity.Transport),
	}
	if identity.GrantRef != nil {
		params.ClientID, params.ConsentRequestID = identity.GrantRef.ClientID, &identity.GrantRef.ConsentRequestID
	}
	count, err := s.q.SetMessageIdentity(ctx, params)
	if err != nil {
		return mapErr(err)
	}
	if count != 1 {
		return domain.ErrForbidden
	}
	return nil
}

func (s *BoundStore) AssertDeviceBinding(ctx context.Context, kindID *uuid.UUID) error {
	identity, ok := app.MessageIdentityFrom(ctx)
	if !ok {
		return fmt.Errorf("unbound message device authority")
	}
	bound, err := s.messageIdentityMatches(ctx, identity)
	if err != nil {
		return mapErr(err)
	}
	if !bound {
		return fmt.Errorf("message identity differs from transaction binding")
	}
	switch identity.Authority {
	case app.MessageAuthorityBearer:
		return mapErr(s.q.AssertDeviceBinding(ctx, kindID))
	case app.MessageAuthorityPlatformSession:
		// Session contract: entry/wake resolves authority; a write in flight completes after logout.
		return nil
	default:
		return fmt.Errorf("non-device identity reached device assertion")
	}
}

func (s *BoundStore) messageIdentityMatches(ctx context.Context, identity app.MessageIdentity) (bool, error) {
	actor := app.ActorFrom(ctx)
	if actor.Anonymous || actor.Requester == uuid.Nil || actor.Effective == uuid.Nil {
		return false, nil
	}
	params := sqlc.NativeMessageIdentityMatchesParams{
		Actor: actor.Effective, Requester: actor.Requester,
		Device: identity.DeviceID, Transport: string(identity.Transport),
	}
	if identity.GrantRef != nil {
		params.ClientID, params.ConsentRequestID = identity.GrantRef.ClientID, &identity.GrantRef.ConsentRequestID
	}
	return s.q.NativeMessageIdentityMatches(ctx, params)
}
