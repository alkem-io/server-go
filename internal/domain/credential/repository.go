package credential

import (
	"context"

	"github.com/google/uuid"
)

type Repository interface {
	// AccessReader is the 004-authz verdict surface (access.go).
	AccessReader

	// Grant validates the role against credential_allowed_role for the
	// resource's entity type before inserting; duplicate grants return
	// domain.ErrConflict.
	Grant(ctx context.Context, c *Credential) error
	// Revoke deletes the credentials with these ids or granted via this source and returns the deleted ids;
	// delegates and dependent memberships follow in the database.
	Revoke(ctx context.Context, ids []uuid.UUID, grantedVia *uuid.UUID) ([]uuid.UUID, error)
}
