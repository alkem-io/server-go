package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// An admin of a subspace holds inviter on its parent space, as the importer writes it for legacy admins. The inviter
// credential follows the admin credentials in the transaction that changes them: it is granted while the actor administers a
// child of the parent and revoked when they administer none. Every admin grant and revoke passes through credentialRepo. Four
// statements remove or write admin credentials without it and call the same step: the creator roles a SQL function writes for
// a new subspace (once for all the subspaces of one creation, at its end), the cascade of a lost entry role and the move of a
// space. The delete of a space does it inside its own statement. Only an admin credential on a space costs a read of its parent,
// and none when the caller has read it; a revoked inviter goes by its key.

// adminChanges keeps what the inviter step has to follow: the (admin, parent space) pairs of admin credentials on a subspace, and
// the admin credentials on a space whose parent nobody has read yet.
type adminChanges struct {
	pairs  []sqlc.SubspaceAdminParentsRow
	spaces []adminOnSpace
}

type adminOnSpace struct{ actor, space uuid.UUID }

// pair records an admin of a space under the parent. A top-level space sits under the platform, so no inviter follows it.
func (c *adminChanges) pair(actor, parent uuid.UUID) {
	if parent != uuid.Nil && parent != entity.PlatformID {
		c.pairs = append(c.pairs, sqlc.SubspaceAdminParentsRow{ActorID: actor, ParentID: parent})
	}
}

// remove also revisits a deleted inviter's pair so a remaining child admin can supply its replacement.
func (c *adminChanges) remove(ctx context.Context, actor, resource uuid.UUID, role, resourceType string) {
	if role == string(credential.RoleInviter) && resourceType == "space" {
		c.pair(actor, resource)
		return
	}
	c.write(ctx, actor, resource, role, resourceType)
}

// write records an admin credential on a space. The caller may already know its parent; otherwise follow reads it.
func (c *adminChanges) write(ctx context.Context, actor, resource uuid.UUID, role, resourceType string) {
	if role != string(credential.RoleAdmin) || resourceType != "space" {
		return
	}
	if parent, ok := credential.ResourceParent(ctx, resource); ok {
		c.pair(actor, parent)
		return
	}
	c.spaces = append(c.spaces, adminOnSpace{actor, resource})
}

// follow brings the actors' inviter credentials in line with the changed pairs.
func (c *adminChanges) follow(ctx context.Context, q *sqlc.Queries) error {
	if len(c.spaces) > 0 {
		ids := make([]uuid.UUID, len(c.spaces))
		for i, admin := range c.spaces {
			ids[i] = admin.space
		}
		rows, err := q.SubspaceParents(ctx, ids)
		if err != nil {
			return err
		}
		parents := make(map[uuid.UUID]uuid.UUID, len(rows))
		for _, row := range rows {
			parents[row.ID] = row.ParentID
		}
		for _, admin := range c.spaces {
			c.pair(admin.actor, parents[admin.space])
		}
	}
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
		case row.Admin && row.Refresh:
			err = q.RefreshSubspaceInviter(ctx, sqlc.RefreshSubspaceInviterParams{ID: row.Inviter, IssuedBy: row.IssuedBy,
				GrantedVia: row.GrantedVia, ExpiresAt: row.ExpiresAt})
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
