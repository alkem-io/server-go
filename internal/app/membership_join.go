package app

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
)

const privilegeJoin = "JOIN"

// Join consumes the declared verdict on the addressed resource.
func (s *MembershipService) Join(ctx context.Context, actor, target uuid.UUID, organization bool) error {
	if err := writer(ctx); err != nil || ActorFrom(ctx).Effective != actor {
		return domain.ErrForbidden
	}
	resourceType, privilege, mode := "space", privilegeJoin, "join"
	if organization {
		resourceType, privilege, mode = "organization", credential.PrivilegeRead, ""
	}
	return s.Repo.WithMembership(ctx, func(ctx context.Context, tx MembershipTx) error {
		if err := requireDecisions(ctx, tx, []AuthorizationDemand{{target, AuthorizationPrivilege(privilege)}}); err != nil {
			return err
		}
		if organization {
			if eligible, err := tx.DomainOrganizations(ctx, actor, &target); err != nil {
				return err
			} else if len(eligible) == 0 {
				return domain.ErrForbidden
			}
		}
		return joinMembership(ctx, tx, actor, target, resourceType, mode, true)
	})
}

func joinMembership(ctx context.Context, tx MembershipTx, actor, target uuid.UUID, resourceType, mode string, interactive bool) error {
	res, err := tx.MembershipResource(ctx, target)
	if err != nil {
		return err
	}
	if res.Type != resourceType || res.EntryRole == "" {
		return domain.ErrNotFound
	}
	addresses, err := tx.InviteTargets(ctx, res, []uuid.UUID{actor}, nil)
	if err != nil {
		return err
	}
	address := addresses[0]
	if interactive && address.Invited {
		return domain.ErrConflict
	}
	if address.Member {
		return nil
	}
	fx := &membershipEffects{tx: tx, entryRole: res.EntryRole, joined: map[uuid.UUID][]string{}, openOnly: true}
	req := kind.MembershipRequest{Actor: actor, Resource: target, EntryRole: res.EntryRole}
	if res.ParentType == "space" && !address.ParentMember {
		if err := fx.JoinAncestors(ctx, req); err != nil {
			return err
		}
	}
	if err := fx.grant(ctx, req, target, res.EntryRole, mode); err != nil {
		return err
	}
	return fx.joinedFacts(ctx, &MembershipRequestRecord{Actor: &actor})
}
