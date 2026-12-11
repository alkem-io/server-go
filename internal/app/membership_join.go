package app

import (
	"context"
	"fmt"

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
		resourceType, privilege, mode = "organization", credential.PrivilegeRead().String(), ""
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
	res, address, err := membershipJoinTarget(ctx, tx, actor, target, resourceType, interactive)
	if err != nil || address.Member {
		return err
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

func membershipJoinTarget(ctx context.Context, tx MembershipTx, actor, target uuid.UUID, resourceType string, interactive bool) (MembershipResource, InviteTarget, error) {
	res, err := tx.MembershipResource(ctx, target)
	if err != nil {
		return res, InviteTarget{}, err
	}
	if res.Type != resourceType || res.EntryRole == "" {
		return res, InviteTarget{}, domain.ErrNotFound
	}
	addresses, err := tx.InviteTargets(ctx, res, []uuid.UUID{actor}, nil)
	if err != nil {
		return res, InviteTarget{}, err
	}
	address := addresses[0]
	if interactive && address.Invited {
		return res, address, domain.ErrConflict
	}
	return res, address, nil
}

type MembershipJoinStep struct {
	ID                  uuid.UUID
	Handle, DisplayName string
	Missing, Open       bool
}

// JoinPreview reads the effective actor's admitted placements in one read-only snapshot.
func (s *MembershipService) JoinPreview(ctx context.Context, target uuid.UUID) ([]JoiningSpace, error) {
	if err := writer(ctx); err != nil {
		return nil, err
	}
	actor := ActorFrom(ctx).Effective
	var joining []JoiningSpace
	err := s.Repository.WithMembershipRead(ctx, func(ctx context.Context, tx MembershipTx) error {
		if err := requireDecisions(ctx, tx, []AuthorizationDemand{{target, privilegeJoin}}); err != nil {
			return err
		}
		res, address, err := membershipJoinTarget(ctx, tx, actor, target, "space", true)
		if err != nil || address.Member {
			return err
		}
		rows, err := tx.MembershipJoinPath(ctx, target, actor, res.EntryRole)
		if err != nil {
			return err
		}
		var path []string
		placements := make([]MembershipPlacement, 0, len(rows))
		for _, row := range rows {
			path = SpaceRouteParts(path, row.Handle)
			switch {
			case row.ID == target:
				placements = append(placements, MembershipPlacement{row.ID, "join"})
			case res.ParentType == "space" && !address.ParentMember && row.Missing:
				if !row.Open {
					return fmt.Errorf("joining requires membership on the parent: %w", domain.ErrInvalid)
				}
				placements = append(placements, MembershipPlacement{Resource: row.ID})
			default:
				continue
			}
			joining = append(joining, JoiningSpace{DisplayName: row.DisplayName, Path: path})
		}
		return AdmitMembershipGrants(ctx, tx, actor, uuid.Nil, res.EntryRole, placements...)
	})
	return joining, err
}
