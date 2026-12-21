// Package entity models the universal entity spine: every authorizable domain
// object has exactly one Entity row carrying its type, parent link, and URL
// handle. All hierarchy traversal (authorization ancestors, subtrees, URL
// path resolution) operates on this spine.
package entity

import (
	"time"

	"github.com/google/uuid"
)

// Type discriminates spine entities. One row per type exists in
// entity_type_config (bootstrap).
type Type string

const (
	TypePlatform            Type = "platform"
	TypeUser                Type = "user"
	TypeOrganization        Type = "organization"
	TypeAccount             Type = "account"
	TypeSpace               Type = "space"
	TypeCollaboration       Type = "collaboration"
	TypeCommunity           Type = "community"
	TypeTimeline            Type = "timeline"
	TypeCommunication       Type = "communication"
	TypeForum               Type = "forum"
	TypeMessaging           Type = "messaging"
	TypeVirtualContributor  Type = "virtual_contributor"
	TypeAIServer            Type = "ai_server"
	TypeAIPersona           Type = "ai_persona"
	TypeKnowledgeBase       Type = "knowledge_base"
	TypeCallout             Type = "callout"
	TypeCalloutContribution Type = "callout_contribution"
	TypeInnovationFlow      Type = "innovation_flow"
	TypeInnovationFlowState Type = "innovation_flow_state"
	TypeRoom                Type = "room"
	TypeCalendarEvent       Type = "calendar_event"
	TypeDiscussion          Type = "discussion"
	TypeInnovationHub       Type = "innovation_hub"
	TypeGuest               Type = "guest"
)

// PlatformID is the fixed UUID of the singleton platform root entity
// (bootstrap migration).
var PlatformID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// LicensingID is the fixed UUID of the licensing umbrella node under the platform: plan definition
// and the plan catalogue's READ sit on it.
var LicensingID = uuid.MustParse("00000000-0000-0000-0000-000000000004")

// Group actors (migration 0053, 004 design-notes §11): credential holders
// expanded into every request's principal set. Anonymous is born with zero
// grants; registered covers authenticated user-class actors.
var (
	AnonymousActorID  = uuid.MustParse("00000000-0000-0000-0000-000000000008")
	RegisteredActorID = uuid.MustParse("00000000-0000-0000-0000-000000000009")
)

// ActorOrAnonymous resolves the gateway's anonymous actor sentinel.
func ActorOrAnonymous(actor uuid.UUID) uuid.UUID {
	if actor == uuid.Nil {
		return AnonymousActorID
	}
	return actor
}

// System organization + account (migration 0054): the orphan-adoption anchor
// for L0 space hosting; referenced by tests and seeds.
var (
	SystemOrganizationID = uuid.MustParse("00000000-0000-0000-0000-00000000000C")
	SystemAccountID      = uuid.MustParse("00000000-0000-0000-0000-00000000000D")
)

// Entity is one node of the spine.
type Entity struct {
	ID       uuid.UUID
	Type     Type
	ParentID uuid.UUID // the platform is its own parent
	// Handle is the URL-addressable name, unique among siblings.
	// Nil for non-addressable entities (shims, rooms, contributions without
	// a stable URL).
	Handle    *string
	CreatedAt time.Time
}

// AncestorEntry is an Entity together with its distance from the start node
// (1 = direct parent) as returned by ancestor traversal.
type AncestorEntry struct {
	Entity
	Depth int
}
