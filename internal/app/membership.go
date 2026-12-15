package app

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

var ErrMembershipRoleLimit = errors.New("membership role capacity reached")

type MembershipService struct {
	Repository MembershipReadRepository
	Boot       *BootService
	Repo       MembershipRepository
	Guard      Guard
	Reader     SubtreeRepository
}

type MembershipPlacement struct {
	Resource uuid.UUID
	Mode     string
}

type MembershipRoleUsage struct {
	Limit   int32
	Limited bool
	Usage   int64
}

type MembershipGrantAdmission interface {
	RoleCapacity(ctx context.Context, actor, request uuid.UUID, role string, placements []MembershipPlacement) (map[uuid.UUID]MembershipRoleUsage, error)
}

// AdmitMembershipGrants checks declared placements and holder limits inside the intent or preview transaction.
func AdmitMembershipGrants(ctx context.Context, tx MembershipGrantAdmission, actor, excludeRequest uuid.UUID, role string, placements ...MembershipPlacement) error {
	usage, err := tx.RoleCapacity(ctx, actor, excludeRequest, role, placements)
	if err != nil {
		return err
	}
	for _, placement := range placements {
		row, ok := usage[placement.Resource]
		if err := row.check(ok); err != nil {
			return err
		}
	}
	return nil
}

func (usage MembershipRoleUsage) check(admitted bool) error {
	if !admitted {
		return domain.ErrForbidden
	}
	if usage.Limited && usage.Usage >= int64(usage.Limit) {
		return errors.Join(kind.ErrRoleCapacity, domain.ErrConflict)
	}
	return nil
}
