package app

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type SpaceMovePlacement struct {
	CurrentParent, SourceRoot, SourceAccount, DestinationRoot uuid.UUID
	OldDepth, NewDepth, SubtreeHeight                         int
	MaxDepth                                                  *int
	SourceVisibility                                          string
	Cyclic                                                    bool
}

func (s *SpaceWriteService) MoveSpace(ctx context.Context, id, parent uuid.UUID, account *uuid.UUID, autoInvite bool, message *string) error {
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if err := writer(ctx); err != nil {
			return err
		}
		repo := tx.SpaceWrites()
		if err := requirePlatformResourceOffer(ctx, tx); err != nil {
			return err
		}
		placement, err := repo.SpaceMovePlacement(ctx, id, parent)
		if err != nil {
			return err
		}
		promoting := parent == entity.PlatformID
		if placement.Cyclic || placement.CurrentParent == parent || (account != nil && !promoting) ||
			(placement.MaxDepth != nil && placement.NewDepth+placement.SubtreeHeight > *placement.MaxDepth) {
			return &ValidationError{Message: "the space cannot move under the selected parent", Cause: domain.ErrInvalid}
		}
		if promoting {
			if err := promoteSpaceHost(ctx, tx, id, placement, account); err != nil {
				return err
			}
		}
		if err := repo.ReparentSpace(ctx, id, placement.CurrentParent, parent); err != nil {
			return err
		}
		if err := moveSpaceMembership(ctx, tx, id, placement, promoting, autoInvite, message); err != nil {
			return err
		}
		if _, err := MovePostDocumentFiles(ctx, tx, id); err != nil {
			return err
		}
		// The moved space only: search brings what is under it along. A failed audit aborts the transaction and its fact.
		return errors.Join(recordResourceMove(ctx, tx, id), EntitySubtreesChanged(ctx, tx, id))
	})
}

func requirePlatformResourceOffer(ctx context.Context, tx Transaction) error {
	allowed, err := tx.Credentials().HasPrivilege(ctx, VerdictActor(ctx), entity.PlatformID, credential.PrivilegeTransferResourceOffer())
	if err != nil {
		return err
	}
	if !allowed {
		return domain.ErrForbidden
	}
	return nil
}

func promoteSpaceHost(ctx context.Context, tx Transaction, id uuid.UUID, placement SpaceMovePlacement, account *uuid.UUID) error {
	if placement.SourceVisibility == "" {
		return domain.ErrUnavailable
	}
	host := placement.SourceAccount
	if account != nil {
		host = *account
	}
	plan, err := admitSpaceHost(ctx, tx, host)
	if err != nil {
		return err
	}
	if err := setSpaceHost(ctx, tx, id, nil, host); err != nil {
		return err
	}
	repo := tx.SpaceWrites()
	if err := repo.SetSpaceVisibility(ctx, id, placement.SourceVisibility); err != nil {
		return err
	}
	return repo.AssignMovedSpacePlan(ctx, id, VerdictActor(ctx), plan)
}

func admitSpaceHost(ctx context.Context, tx Transaction, account uuid.UUID) (uuid.UUID, error) {
	plans, err := tx.SpaceWrites().SpaceMovePlans(ctx, account)
	if err != nil {
		return uuid.Nil, err
	}
	if plan, err := choosePlan(plans, nil); err == nil {
		return *plan, nil
	}
	if len(plans) == 0 {
		return uuid.Nil, domain.ErrEntitlement
	}
	allowed, err := tx.Credentials().HasPrivilege(ctx, VerdictActor(ctx), account, credential.PrivilegeAccountLicenseManage())
	if err != nil {
		return uuid.Nil, err
	}
	if !allowed {
		return uuid.Nil, domain.ErrEntitlement
	}
	return plans[0].ID, nil
}

func setSpaceHost(ctx context.Context, tx Transaction, space uuid.UUID, previous *uuid.UUID, account uuid.UUID) error {
	if err := tx.SpaceWrites().SetSpaceAccount(ctx, space, previous, account); err != nil {
		return err
	}
	return tx.References().Replace(ctx, space, "host", []uuid.UUID{account})
}
