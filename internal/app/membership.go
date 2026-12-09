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

type MembershipGrantAdmission interface {
	RoleCapacity(ctx context.Context, resource uuid.UUID, role string, actor, request uuid.UUID, mode string) (*int32, int64, error)
}

// AdmitMembershipGrant checks declared placement and holder limits within the intent transaction.
func AdmitMembershipGrant(ctx context.Context, tx MembershipGrantAdmission, resource, actor, excludeRequest uuid.UUID, role, mode string) error {
	limit, usage, err := tx.RoleCapacity(ctx, resource, role, actor, excludeRequest, mode)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.ErrForbidden
	}
	if err == nil && limit != nil && usage >= int64(*limit) {
		return errors.Join(kind.ErrRoleCapacity, domain.ErrConflict)
	}
	return err
}
