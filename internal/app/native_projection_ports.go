package app

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ProjectedNode source metadata is sanitized by the canonical SQL projection.
// OwnerID is internal identity, not permission to disclose the owner's fields.
type ProjectedNode struct {
	ID                uuid.UUID
	EntityType        string
	IsSpace           bool
	Kind              string
	OwnerID           uuid.UUID
	OwningSpaceID     *uuid.UUID
	Subject           string
	Name              string
	AvatarLocatorID   *uuid.UUID
	AvatarReadable    bool
	Topic             string
	ProjectedParentID *uuid.UUID
	Readable          bool
	Joined            bool
	ExplicitLeft      bool
	Privileges        []string
	ProvenanceActors  []uuid.UUID
	CreatedAt         time.Time
	NextExpiry        *time.Time
}

type ProjectionQuery struct {
	ActorID uuid.UUID
	// Nil discovers readable nodes for authenticated actors. AnonymousActorID requires
	// explicit nonnil IDs or a root; an empty slice selects none.
	IDs []uuid.UUID
	// RootID restricts candidates to its structural subtree before authorization.
	RootID *uuid.UUID
	// ConversationRooms scopes unrooted discovery to the viewer's conversations plus these room IDs.
	// A nonnil empty slice discovers conversations alone. Nil leaves discovery unchanged.
	ConversationRooms []uuid.UUID
}

// NativeProjectionRepository serves the current visible projection.
type NativeProjectionRepository interface {
	// WorldReadable annotates caller-selected IDs only; absent IDs are false.
	WorldReadable(context.Context, []uuid.UUID) (map[uuid.UUID]bool, error)
	ProjectedNodes(context.Context, ProjectionQuery) ([]ProjectedNode, error)
}
