package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

// An admin of a subspace holds inviter on its parent space, as the importer writes it for legacy admins. The inviter
// credential follows the admin credentials in the transaction that changes them: it is granted while the actor administers a
// child of the parent and revoked when they administer none. Every admin grant and revoke passes through credentialRepo. Four
// statements remove or write admin credentials without it and call the same step: the creator roles a SQL function writes for
// a new subspace (once for all the subspaces of one creation, at its end), the cascade of a lost entry role and the move of a
// space. The delete of a space does it inside its own statement. Only an admin credential costs a parent lookup, and a revoked
// inviter goes by its key.

// adminChanges keeps the (admin, parent space) pairs of the admin credentials among the changed ones that sit on a subspace.
type adminChanges struct {
	pairs []sqlc.SubspaceAdminParentsRow
}

func (c *adminChanges) add(actor, parentSpace uuid.UUID, role string) {
	if role == string(credential.RoleAdmin) && parentSpace != uuid.Nil {
		c.pairs = append(c.pairs, sqlc.SubspaceAdminParentsRow{ActorID: actor, ParentID: parentSpace})
	}
}

// follow brings the actors' inviter credentials in line with the changed pairs.
func (c adminChanges) follow(ctx context.Context, q *sqlc.Queries) error {
	return followSubspaceAdmins(ctx, q, c.pairs)
}

// spaceAdminPairs is every admin of the space with its current parent space, the pairs a move leaves behind.
func spaceAdminPairs(ctx context.Context, q *sqlc.Queries, space uuid.UUID) ([]sqlc.SubspaceAdminParentsRow, error) {
	return q.SubspaceAdminParents(ctx, space)
}

func followSubspaceAdmins(ctx context.Context, q *sqlc.Queries, pairs []sqlc.SubspaceAdminParentsRow) error {
	if len(pairs) == 0 {
		return nil
	}
	var actors, parents []uuid.UUID
	seen := make(map[sqlc.SubspaceAdminParentsRow]bool, len(pairs))
	for _, pair := range pairs { // the distinct pairs: a creation records its creator once for each subspace
		if !seen[pair] {
			seen[pair] = true
			actors, parents = append(actors, pair.ActorID), append(parents, pair.ParentID)
		}
	}
	rows, err := q.SubspaceInviterChanges(ctx, sqlc.SubspaceInviterChangesParams{Actors: actors, Parents: parents})
	if err != nil {
		return err
	}
	var revoke []uuid.UUID
	for _, row := range rows {
		switch {
		case row.Admin && row.Inviter == uuid.Nil:
			_, err = q.GrantCredential(ctx, sqlc.GrantCredentialParams{ActorID: row.ActorID, Role: sqlc.AuthzRelation(credential.RoleInviter),
				ResourceID: row.ParentID, IssuedBy: row.IssuedBy, GrantedVia: row.GrantedVia, ExpiresAt: row.ExpiresAt})
		case !row.Admin && row.Inviter != uuid.Nil:
			revoke = append(revoke, row.Inviter)
		}
		if err != nil {
			return err
		}
	}
	if len(revoke) == 0 {
		return nil
	}
	return q.RevokeCredentialsByID(ctx, revoke)
}
