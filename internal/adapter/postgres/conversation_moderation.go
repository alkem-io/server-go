package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

var _ app.ConversationUpdateRepository = (*Store)(nil)

func (s *Store) UpdateConversation(ctx context.Context, in app.ConversationUpdate) (app.ConversationUpdateResult, error) {
	var state app.ConversationUpdateResult
	err := s.writeRoomMessage(ctx, func(ctx context.Context, bound *BoundStore) error {
		direct, err := bound.q.ConversationModerationRoom(ctx, in.Room)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrForbidden
		}
		if err != nil {
			return err
		}
		if direct && in.Change != app.ConversationInvite {
			// The canonical direct pair has an implicit face and equal-power peers.
			return domain.ErrForbidden
		}
		if err := bound.authorizeConversationUpdate(ctx, in); err != nil {
			return err
		}
		state, err = bound.updateConversation(ctx, in, direct)
		if err != nil || in.Change == app.ConversationKick || in.Change == app.ConversationBan || in.Change == app.ConversationUnban {
			return err
		}
		if err := bound.q.MarkRoomChanges(ctx, []uuid.UUID{in.Room}); err != nil { // a name, avatar or role leaves no row
			return err
		}
		return bound.q.NotifyConversationUpdate(ctx, sqlc.NotifyConversationUpdateParams{
			RoomID: in.Room, WakeChannel: pgscope.NativeStreamChannel,
		})
	})
	return state, mapErr(err)
}

func (s *BoundStore) authorizeConversationUpdate(ctx context.Context, in app.ConversationUpdate) error {
	privilege := app.AuthorizationPrivilege("GRANT")
	if in.Change == app.ConversationRename || in.Change == app.ConversationAvatar {
		privilege = "UPDATE"
	}
	demands := []app.AuthorizationDemand{{Target: in.Room, Privilege: "READ"}, {Target: in.Room, Privilege: privilege}}
	decisions, err := s.EvaluateAuthorization(ctx, demands, false)
	if err != nil {
		return err
	}
	if len(decisions) != len(demands) || slices.ContainsFunc(decisions, func(d app.AuthorizationDecision) bool { return !d.Allowed }) {
		return domain.ErrForbidden
	}
	return nil
}

func (s *BoundStore) updateConversation(ctx context.Context, in app.ConversationUpdate, direct bool) (app.ConversationUpdateResult, error) {
	switch in.Change {
	case app.ConversationRename:
		return app.ConversationUpdateResult{RoomComputedState: app.RoomComputedState{Name: in.Name}}, s.q.RenameGroupConversation(ctx, sqlc.RenameGroupConversationParams{RoomID: in.Room, Name: in.Name})
	case app.ConversationAvatar:
		locator, err := s.SetMatrixRoomAvatar(ctx, in.Room, in.Avatar)
		if err != nil || locator == uuid.Nil {
			return app.ConversationUpdateResult{}, err
		}
		return app.ConversationUpdateResult{RoomComputedState: app.RoomComputedState{AvatarLocatorID: &locator}}, nil
	case app.ConversationInvite:
		return app.ConversationUpdateResult{}, s.inviteConversationParticipant(ctx, in, direct)
	case app.ConversationKick:
		return app.ConversationUpdateResult{}, s.removeConversationParticipant(ctx, in, "leave")
	case app.ConversationBan:
		return app.ConversationUpdateResult{}, s.removeConversationParticipant(ctx, in, "ban")
	case app.ConversationUnban:
		return app.ConversationUpdateResult{}, s.unbanConversationParticipant(ctx, in)
	case app.ConversationPowerLevels:
		powers, err := s.updateConversationPowers(ctx, in)
		return app.ConversationUpdateResult{Powers: powers}, err
	default:
		return app.ConversationUpdateResult{}, domain.ErrInvalid
	}
}

func (s *BoundStore) inviteConversationParticipant(ctx context.Context, in app.ConversationUpdate, direct bool) error {
	member, err := s.conversationCandidate(ctx, in)
	if err != nil {
		return err
	}
	if !member.Active || member.Banned || direct && !member.DirectPeer {
		return domain.ErrForbidden
	}
	// Addition observes the same recipient contact verdict as conversation creation.
	verdicts, err := s.EvaluateAuthorization(ctx, []app.AuthorizationDemand{{Target: in.Target, Privilege: "CREATE_MESSAGE"}}, false)
	if err != nil {
		return err
	}
	if len(verdicts) != 1 || !verdicts[0].Allowed {
		return domain.ErrForbidden
	}
	if member.AlreadyJoined {
		return nil
	}
	if !direct && member.Members >= app.MaxConversationMembers {
		return &app.ValidationError{Message: fmt.Sprintf("group is full: %d people, maximum is %d", member.Members, app.MaxConversationMembers),
			Cause: domain.ErrInvalid}
	}
	role := sqlc.AuthzRelationMember
	if direct {
		role = sqlc.AuthzRelationAdmin
	}
	if err := s.q.GrantConversationRole(ctx, sqlc.GrantConversationRoleParams{RoomID: in.Room, Target: in.Target, Role: role}); err != nil {
		return err
	}
	// The join follows any earlier leave in the timeline, so the member a client applies last is the current one.
	if err := s.recordConversationMembership(ctx, in.Room, in.Target, "join"); err != nil {
		return err
	}
	return s.q.ConversationMembershipChanged(ctx, in.Room)
}

func (s *BoundStore) removeConversationParticipant(ctx context.Context, in app.ConversationUpdate, membership string) error {
	blocked, err := s.q.ConversationTargetCanGrant(ctx, sqlc.ConversationTargetCanGrantParams{RoomID: in.Room, Target: in.Target})
	if err != nil {
		return err
	}
	if blocked {
		return domain.ErrForbidden
	}
	removed, err := s.q.RevokeConversationRole(ctx, sqlc.RevokeConversationRoleParams{RoomID: in.Room, Target: in.Target, Role: sqlc.AuthzRelationMember})
	if err != nil {
		return err
	}
	if removed == 0 {
		return domain.ErrForbidden
	}
	if err := s.q.ConversationMembershipChanged(ctx, in.Room); err != nil {
		return err
	}
	if err := s.clearConversationMute(ctx, in.Room, in.Target); err != nil {
		return err
	}
	s.recordAccessChange(accessActor, in.Target)
	return s.recordConversationMembership(ctx, in.Room, in.Target, membership)
}

func (s *BoundStore) unbanConversationParticipant(ctx context.Context, in app.ConversationUpdate) error {
	member, err := s.conversationCandidate(ctx, in)
	if err != nil {
		return err
	}
	if !member.Banned {
		return domain.ErrForbidden
	}
	if err := s.q.ConversationMembershipChanged(ctx, in.Room); err != nil {
		return err
	}
	return s.recordConversationMembership(ctx, in.Room, in.Target, "leave")
}

func (s *BoundStore) conversationCandidate(ctx context.Context, in app.ConversationUpdate) (sqlc.ConversationInviteCandidateRow, error) {
	candidate, err := s.q.ConversationInviteCandidate(ctx, sqlc.ConversationInviteCandidateParams{RoomID: in.Room, Target: in.Target})
	if errors.Is(err, pgx.ErrNoRows) {
		return candidate, domain.ErrForbidden
	}
	return candidate, err
}

func (s *BoundStore) updateConversationPowers(ctx context.Context, in app.ConversationUpdate) (app.RoomPowerLevels, error) {
	viewer := app.VerdictActor(ctx)
	query := app.RoomMembershipQuery{ActorID: viewer, RoomIDs: []uuid.UUID{in.Room}}
	rooms, err := readNativeRoster(ctx, s, query, nil)
	if err != nil {
		return app.RoomPowerLevels{}, err
	}
	if len(rooms) != 1 || !rooms[0].Readable {
		return app.RoomPowerLevels{}, domain.ErrForbidden
	}
	room := rooms[0]
	current := room.ProjectedPowerLevels(viewer)
	changes, err := conversationPowerChanges(room.Members, current, in.Powers)
	if err != nil || len(changes) == 0 {
		return current, err
	}
	actors := slices.SortedFunc(maps.Keys(changes), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	for _, id := range actors {
		if err := s.setConversationRole(ctx, in.Room, id, changes[id] == 100); err != nil {
			return app.RoomPowerLevels{}, err
		}
	}
	if err := s.q.ConversationMembershipChanged(ctx, in.Room); err != nil {
		return app.RoomPowerLevels{}, err
	}
	rooms, err = readNativeRoster(ctx, s, query, nil)
	if err != nil {
		return app.RoomPowerLevels{}, err
	}
	if len(rooms) != 1 || !rooms[0].Readable {
		return app.RoomPowerLevels{}, domain.ErrForbidden
	}
	return rooms[0].ProjectedPowerLevels(viewer), nil
}

func conversationPowerChanges(members []app.RoomMember, current, requested app.RoomPowerLevels) (map[uuid.UUID]int, error) {
	if !samePowerPolicy(current, requested) {
		return nil, domain.ErrInvalid
	}
	joined := make(map[uuid.UUID]bool, len(members))
	for _, member := range members {
		joined[member.ActorID] = member.Membership == "join"
	}
	for id := range requested.Users {
		if !joined[id] {
			return nil, domain.ErrInvalid
		}
	}
	changes := make(map[uuid.UUID]int)
	for id, active := range joined {
		level := requested.Users[id]
		if !active || level == current.Users[id] {
			continue
		}
		if level != 0 && level != 100 {
			return nil, domain.ErrInvalid
		}
		changes[id] = level
	}
	return changes, nil
}

func samePowerPolicy(current, requested app.RoomPowerLevels) bool {
	return current.Ban == requested.Ban && maps.Equal(current.Events, requested.Events) &&
		current.EventsDefault == requested.EventsDefault && current.Invite == requested.Invite &&
		current.Kick == requested.Kick && current.NotifyRoom == requested.NotifyRoom &&
		current.Redact == requested.Redact && current.StateDefault == requested.StateDefault &&
		current.UsersDefault == requested.UsersDefault
}

func (s *BoundStore) setConversationRole(ctx context.Context, room, target uuid.UUID, admin bool) error {
	previous, next := sqlc.AuthzRelationAdmin, sqlc.AuthzRelationMember
	if admin {
		previous, next = next, previous
	}
	if err := s.q.GrantConversationRole(ctx, sqlc.GrantConversationRoleParams{RoomID: room, Target: target, Role: next}); err != nil {
		return err
	}
	removed, err := s.q.RevokeConversationRole(ctx, sqlc.RevokeConversationRoleParams{RoomID: room, Target: target, Role: previous})
	if removed != 0 {
		s.recordAccessChange(accessActor, target)
	}
	return err
}
