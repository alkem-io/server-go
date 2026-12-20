package app

import (
	"context"
	"errors"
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
	fx := &membershipEffects{tx: tx, entryRole: res.EntryRole, joined: map[uuid.UUID][]string{}}
	req := kind.MembershipRequest{Actor: actor, Resource: target, EntryRole: res.EntryRole}
	if res.ParentType == "space" && !address.ParentMember {
		// the joiner's own JOIN verdict on each missing ancestor admits it, so an open subspace opens no closed parent
		ancestors, err := tx.MissingAncestors(ctx, target, actor, res.EntryRole, false)
		if err != nil {
			return err
		}
		demands := make([]AuthorizationDemand, len(ancestors))
		for i, id := range ancestors {
			demands[i] = AuthorizationDemand{id, privilegeJoin}
		}
		if err := requireDecisions(ctx, tx, demands); errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrForbidden) {
			return fmt.Errorf("joining requires membership on the parent: %w", domain.ErrInvalid)
		} else if err != nil {
			return err
		}
		for _, id := range ancestors {
			if err := fx.grant(ctx, req, id, res.EntryRole, ""); err != nil {
				return err
			}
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
	Handle, DisplayName string
	Placement, Open     bool
	Invited, Admits     bool
	Capacity            MembershipRoleUsage
}

// JoinPreview reads the effective actor's direct-join placements. Without JOIN
// there are no placements, even when the caller can read the membership preview.
func (s *MembershipService) JoinPreview(ctx context.Context, target uuid.UUID) ([]JoiningSpace, error) {
	if writer(ctx) != nil {
		return nil, nil
	}
	rows, err := s.Repository.MembershipJoinPreview(ctx, target, VerdictActor(ctx))
	if err != nil {
		return nil, err
	}
	var path []string
	var joining []JoiningSpace
	for _, row := range rows {
		if row.Invited {
			return nil, domain.ErrConflict
		}
		path = SpaceRouteParts(path, row.Handle)
		if !row.Placement {
			continue
		}
		if !row.Open {
			return nil, fmt.Errorf("joining requires membership on the parent: %w", domain.ErrInvalid)
		}
		joining = append(joining, JoiningSpace{DisplayName: row.DisplayName, Path: path})
	}
	for _, row := range rows {
		if row.Placement {
			if err := row.Capacity.check(row.Admits); err != nil {
				return nil, err
			}
		}
	}
	return joining, nil
}
