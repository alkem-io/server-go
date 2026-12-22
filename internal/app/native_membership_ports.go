package app

import (
	"context"
	"time"

	"github.com/google/uuid"
)

type RoomMembershipQuery struct {
	ActorID          uuid.UUID
	RoomIDs          []uuid.UUID
	RequestedMembers []uuid.UUID
	TimelineSenders  map[uuid.UUID][]uuid.UUID
	Lazy             bool
	FullRosterRooms  map[uuid.UUID]bool
	DeliveredMembers map[uuid.UUID][]uuid.UUID
}

func (q RoomMembershipQuery) LazyRoom(id uuid.UUID) bool {
	return q.Lazy && !q.FullRosterRooms[id]
}

type RoomMember struct {
	ActorID    uuid.UUID
	Membership string
	Privileges []string
	PowerLevel int
}

// RoomPowerLevels keeps actor UUIDs internal; the Matrix adapter serializes user IDs.
type RoomPowerLevels struct {
	Users         map[uuid.UUID]int
	UsersDefault  int
	Events        map[string]int
	EventsDefault int
	StateDefault  int
	Ban           int
	Kick          int
	Redact        int
	Invite        int
	NotifyRoom    int
}

type RoomMembership struct {
	Exists         bool
	RoomID         uuid.UUID
	IsSpace        bool
	IsConversation bool
	IsDirect       bool
	Readable       bool
	Joined         bool
	ExplicitLeft   bool
	JoinedCount    int
	Members        []RoomMember
	PowerLevels    RoomPowerLevels
	// Internal dependencies include potential roster candidates even while inactive.
	ProvenanceActors []uuid.UUID
	// Includes the viewer's and roster members' relevant verdict expiries.
	NextExpiry *time.Time
}

// NativeMembershipRepository reads the current roster under the viewer's READ verdict.
type NativeMembershipRepository interface {
	Memberships(context.Context, RoomMembershipQuery) ([]RoomMembership, error)
}
