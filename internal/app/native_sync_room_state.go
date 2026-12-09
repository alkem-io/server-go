package app

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// RoomStateView is a room's complete current state as the actor may see it (B′): M6's computed state with M5's
// whole roster and the faces of those members.
type RoomStateView struct {
	Events   []SyncStateEvent
	Members  RoomMembership
	Profiles map[uuid.UUID]SyncProfile
}

// RoomState serves the current roster to joined readers, or to a signed-out viewer with current READ.
func (s *NativeSyncService) RoomState(ctx context.Context, actor, room uuid.UUID) (RoomStateView, error) {
	return inSnapshot(ctx, s, func(ctx context.Context, r *reading) (RoomStateView, error) { return r.roomState(ctx, actor, room) })
}

func (s *reading) roomState(ctx context.Context, actor, room uuid.UUID) (RoomStateView, error) {
	ms, err := s.Membership.Memberships(ctx, RoomMembershipQuery{ActorID: actor, RoomIDs: []uuid.UUID{room}})
	if err != nil {
		return RoomStateView{}, fmt.Errorf("room state members: %w", err)
	}
	if len(ms) == 0 || !ms[0].Exists {
		return RoomStateView{}, domain.ErrNotFound
	}
	if !ms[0].Readable || !ms[0].Joined && actor != entity.AnonymousActorID {
		return RoomStateView{}, domain.ErrForbidden
	}
	members := map[uuid.UUID]RoomMembership{room: ms[0]}
	profiles, err := s.Profiles.Profiles(ctx, actor, memberActors(members))
	if err != nil {
		return RoomStateView{}, fmt.Errorf("room state profiles: %w", err)
	}
	public, err := s.worldReadable(ctx, []uuid.UUID{room})
	if err != nil {
		return RoomStateView{}, fmt.Errorf("room state: %w", err)
	}
	states, err := s.Renderer.RoomStates(ctx, actor, []uuid.UUID{room}, SyncRoomFacts{Members: members, Profiles: profiles,
		WorldReadable: public})
	if err != nil {
		return RoomStateView{}, fmt.Errorf("room state: %w", err)
	}
	events, ok := states[room]
	if !ok {
		return RoomStateView{}, domain.ErrForbidden
	}
	return RoomStateView{Events: events, Members: ms[0], Profiles: profiles}, nil
}
