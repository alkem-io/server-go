package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// An admin of a subspace holds inviter on its parent space, as the legacy import wrote it for legacy admins. The inviter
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

// write records a credential written or removed. Only an admin credential on a space can change an inviter; its space's parent
// is the one the caller read, or is read once for all such credentials in follow.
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
func (c *adminChanges) follow(ctx context.Context, b *BoundStore) error {
	if len(c.spaces) > 0 {
		ids := make([]uuid.UUID, len(c.spaces))
		for i, admin := range c.spaces {
			ids[i] = admin.space
		}
		rows, err := b.q.SubspaceParents(ctx, ids)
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
	return b.followSubspaceAdmins(ctx, c.pairs)
}

// spaceAdminPairs is every admin of the space with its current parent space, the pairs a move leaves behind.
func spaceAdminPairs(ctx context.Context, q *sqlc.Queries, space uuid.UUID) ([]sqlc.SubspaceAdminParentsRow, error) {
	return q.SubspaceAdminParents(ctx, space)
}

func (s *BoundStore) followSubspaceAdmins(ctx context.Context, pairs []sqlc.SubspaceAdminParentsRow) error {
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
	rows, err := s.q.SubspaceInviterChanges(ctx, sqlc.SubspaceInviterChangesParams{Actors: actors, Parents: parents})
	if err != nil {
		return err
	}
	var revoke []uuid.UUID
	for _, row := range rows {
		switch {
		case row.Admin && row.Inviter == uuid.Nil:
			_, err = s.q.GrantCredential(ctx, sqlc.GrantCredentialParams{ActorID: row.ActorID, Role: sqlc.AuthzRelation(credential.RoleInviter),
				ResourceID: row.ParentID, IssuedBy: row.IssuedBy, GrantedVia: row.GrantedVia, ExpiresAt: row.ExpiresAt})
		case row.Admin && row.Refresh:
			err = s.q.RefreshSubspaceInviter(ctx, sqlc.RefreshSubspaceInviterParams{ID: row.Inviter, IssuedBy: row.IssuedBy,
				GrantedVia: row.GrantedVia, ExpiresAt: row.ExpiresAt})
			if row.Shortens {
				s.recordCredentialLoss(row.ActorID, row.InviterType)
			}
		case !row.Admin && row.Inviter != uuid.Nil:
			s.recordCredentialLoss(row.ActorID, row.InviterType)
			revoke = append(revoke, row.Inviter)
		}
		if err != nil {
			return err
		}
	}
	if len(revoke) == 0 {
		return nil
	}
	return s.q.RevokeCredentialsByID(ctx, revoke)
}
