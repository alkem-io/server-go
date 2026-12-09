package credential

import (
	"context"

	"github.com/google/uuid"
)

// PrivilegeRead gates visibility; its absence masks existence.
const PrivilegeRead = "READ"

// AccessReader reads decisions for the actual bound effective actor only.
// Anonymous is the declared nonzero actor; the argument cannot override binding.
type AccessReader interface {
	// Decide returns answers in target order, then privilege order, in one evaluation.
	Decide(ctx context.Context, actorID uuid.UUID, targets []uuid.UUID, privileges []string) ([]bool, error)
	// HasPrivilege is the boolean form of Decide for a single privilege.
	HasPrivilege(ctx context.Context, actorID, targetID uuid.UUID, privilege string) (bool, error)
}
