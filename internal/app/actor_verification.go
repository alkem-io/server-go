package app

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

type VerificationEdge struct {
	Current, Next           string
	Privilege               credential.Privilege
	At                      time.Time
	RequestedAt, VerifiedAt *time.Time
	VerifiedBy              *uuid.UUID
}

type OrganizationVerificationTx interface {
	Credentials() credential.Repository
	VerificationEdge(context.Context, uuid.UUID, string) (VerificationEdge, error)
	ApplyVerification(context.Context, uuid.UUID, VerificationEdge) error
}

type OrganizationVerification struct {
	Write func(context.Context, func(context.Context, OrganizationVerificationTx) error) error
}

func (s *OrganizationVerification) Apply(ctx context.Context, id uuid.UUID, event string) error {
	return s.Write(ctx, func(ctx context.Context, tx OrganizationVerificationTx) error {
		edge, err := tx.VerificationEdge(ctx, id, event)
		if err != nil {
			return err
		}
		if edge.Privilege == (credential.Privilege{}) {
			return domain.ErrInvalid
		}
		actor := VerdictActor(ctx)
		allowed, err := tx.Credentials().HasPrivilege(ctx, actor, id, edge.Privilege)
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		switch edge.Next {
		case "verification_pending":
			edge.RequestedAt = &edge.At
		case "manually_verified":
			edge.VerifiedAt, edge.VerifiedBy = &edge.At, &actor
		case "not_verified":
			edge.RequestedAt, edge.VerifiedAt, edge.VerifiedBy = nil, nil, nil
		}
		return tx.ApplyVerification(ctx, id, edge)
	})
}
