package app

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type NativeMembershipService struct {
	Repository NativeMembershipRepository
}

func (s *NativeMembershipService) Memberships(ctx context.Context, query RoomMembershipQuery) ([]RoomMembership, error) {
	actor := ActorFrom(ctx)
	if actor.Requester == uuid.Nil || actor.Effective == uuid.Nil || query.ActorID != actor.Effective ||
		(actor.Anonymous && query.ActorID != entity.AnonymousActorID) {
		return nil, fmt.Errorf("native membership requires an actor: %w", domain.ErrForbidden)
	}
	ids := slices.Clone(query.RoomIDs)
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	ids = slices.Compact(ids)
	query.RoomIDs = ids
	rooms, err := s.Repository.Memberships(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("project native memberships: %w", err)
	}
	return ProjectNativeMemberships(rooms, query), nil
}

func ProjectNativeMemberships(rooms []RoomMembership, query RoomMembershipQuery) []RoomMembership {
	out := make([]RoomMembership, len(rooms))
	for i, room := range rooms {
		out[i] = projectNativeMembership(room, query)
	}
	return out
}

func projectNativeMembership(room RoomMembership, query RoomMembershipQuery) RoomMembership {
	if !room.Readable {
		return RoomMembership{RoomID: room.RoomID, Exists: room.Exists}
	}
	anonymous := query.ActorID == entity.AnonymousActorID
	lazy := query.LazyRoom(room.RoomID)
	senders := query.TimelineSenders[room.RoomID]
	room.PowerLevels = room.ProjectedPowerLevels(query.ActorID)
	current := make(map[uuid.UUID]bool, len(room.Members))
	selection := make([]RoomMember, 0, len(room.Members))
	room.JoinedCount = 0
	for _, member := range room.Members {
		if anonymous && (member.ActorID == entity.AnonymousActorID || !slices.Contains(senders, member.ActorID)) {
			continue
		}
		current[member.ActorID] = member.Membership == "join" || member.Membership == "ban"
		if member.Membership == "join" {
			room.JoinedCount++
		}
		switch {
		case !lazy, member.Membership == "ban", member.ActorID == query.ActorID,
			slices.Contains(query.RequestedMembers, member.ActorID), slices.Contains(senders, member.ActorID):
			selection = append(selection, RoomMember{ActorID: member.ActorID, Membership: member.Membership,
				PowerLevel: room.PowerLevels.Users[member.ActorID]})
		}
	}
	if room.IsConversation && !anonymous {
		for _, id := range query.DeliveredMembers[room.RoomID] {
			if !current[id] {
				selection = append(selection, RoomMember{ActorID: id, Membership: "leave"})
			}
		}
	}
	slices.SortFunc(selection, func(a, b RoomMember) int { return bytes.Compare(a.ActorID[:], b.ActorID[:]) })
	room.Members = selection
	return room
}

func (room RoomMembership) ProjectedPowerLevels(actorID uuid.UUID) RoomPowerLevels {
	powers := RoomPowerLevels{
		Users: map[uuid.UUID]int{}, Events: map[string]int{},
		StateDefault: 100, Ban: 100, Kick: 100, Redact: 50, Invite: 100, NotifyRoom: nativeNotifyRoomLevel,
	}
	if room.IsSpace {
		powers.EventsDefault = 100
	}
	if room.IsDirect {
		powers.Redact = 101 // above every level: each party removes only what it sent
	}
	if actorID == entity.AnonymousActorID {
		return powers
	}
	for _, member := range room.Members {
		if member.Membership == "join" {
			level := nativePrivilegePower(member.Privileges, room.IsConversation, member.ActorID == actorID)
			if level != powers.UsersDefault {
				powers.Users[member.ActorID] = level
			}
		}
	}
	return powers
}

// nativeNotifyRoomLevel is the power level a room's notifications.room level asks of a sender to notify the whole room.
const nativeNotifyRoomLevel = 50

// NativeNotifiesRoom is whether a member's privileges in a room reach its notifications.room level, by the rule that
// projects the power levels clients read (the push rules' sender_notification_permission).
func NativeNotifiesRoom(privileges []string, conversation bool) bool {
	return nativePrivilegePower(privileges, conversation, false) >= nativeNotifyRoomLevel
}

func nativePrivilegePower(privileges []string, conversation, viewer bool) int {
	switch {
	case conversation && slices.Contains(privileges, "GRANT"):
		return 100
	case slices.Contains(privileges, "DELETE_MESSAGE"):
		return 50
	case viewer && slices.Contains(privileges, "READ") && !slices.Contains(privileges, "CREATE_MESSAGE"):
		return -1
	default:
		return 0
	}
}
