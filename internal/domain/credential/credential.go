// Package credential models generalized role grants: an actor holds a
// generic role (member, lead, admin, owner, ...) scoped to any entity in the
// spine. One mechanism for space membership, organization membership,
// platform roles, and account admin. Multiple roles per (actor, resource)
// stack — uniqueness is on the (actor, role, resource) triple.
//
// Audience-level access (public/registered) is expressed as reader-role
// credentials held by the group actors (…008 anonymous, …009 registered) and
// evaluated by the verdict like any grant (004-R1 §12); other derivable grants
// (self-management, subspace-admin) are computed in the authz layer, never stored.
package credential

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Role names are GENERIC — the kind of role follows from the entity type of
// the resource (credential_allowed_role is the per-type vocabulary).
type Role string

const (
	RoleMember  Role = "member"
	RoleLead    Role = "lead"
	RoleAdmin   Role = "admin"
	RoleOwner   Role = "owner"
	RoleInviter Role = "inviter" // on a parent space: the actor administers one of its subspaces
	// Read-only audience roles (004-R1 §12): the face-vs-contents pair.
	RoleViewer     Role = "viewer"      // READ (contents) ⇒ READ_META (face)
	RoleMetaViewer Role = "meta-viewer" // READ_META only (the card; non-cascading)
)

type Credential struct {
	ID         uuid.UUID
	ActorID    uuid.UUID // user, org, VC, or space entity
	Role       Role
	ResourceID uuid.UUID // the scoped entity (space, org, platform, account, ...)
	// ResourceType is joined on admission — computed privilege
	// names key on (role, resource type); empty on write paths.
	ResourceType string
	IssuedBy     *uuid.UUID
	GrantedVia   *uuid.UUID // the membership request or attestation the grant came from; its revocation key
	ExpiresAt    *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

type resourceParentKey struct{}

type resourceParent struct{ resource, parent uuid.UUID }

// WithResourceParent tells the credential repository the parent of a resource the caller has already read, so that writing an
// admin credential on that resource needs no lookup of its parent.
func WithResourceParent(ctx context.Context, resource, parent uuid.UUID) context.Context {
	return context.WithValue(ctx, resourceParentKey{}, resourceParent{resource, parent})
}

// ResourceParent is the parent the caller read for the resource, when it did.
func ResourceParent(ctx context.Context, resource uuid.UUID) (uuid.UUID, bool) {
	known, ok := ctx.Value(resourceParentKey{}).(resourceParent)
	return known.parent, ok && known.resource == resource
}
