package app

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type membershipRepositoryFunc func(context.Context, RoomMembershipQuery) ([]RoomMembership, error)

func (f membershipRepositoryFunc) Memberships(ctx context.Context, query RoomMembershipQuery) ([]RoomMembership, error) {
	return f(ctx, query)
}

func TestNativeV01MembershipKeepsOneCompleteBatch(t *testing.T) {
	actor := uuid.New()
	ctx := WithActor(context.Background(), ActorContext{Requester: actor, Effective: actor})
	ids := make([]uuid.UUID, 205)
	for i := range ids {
		ids[i] = uuid.New()
	}
	var calls []int
	service := NativeMembershipService{Repository: membershipRepositoryFunc(func(_ context.Context, query RoomMembershipQuery) ([]RoomMembership, error) {
		calls = append(calls, len(query.RoomIDs))
		out := make([]RoomMembership, len(query.RoomIDs))
		for i, id := range query.RoomIDs {
			out[i] = RoomMembership{RoomID: id, Readable: true, Joined: true, IsConversation: true, Members: []RoomMember{{ActorID: actor, Membership: "join"}}}
		}
		return out, nil
	})}
	input := append(append([]uuid.UUID{}, ids...), ids[0])
	rooms, err := service.Memberships(ctx, RoomMembershipQuery{ActorID: actor, RoomIDs: input})
	require.NoError(t, err)
	require.Len(t, rooms, 205)
	require.Equal(t, []int{205}, calls, "one request retains one complete room set")
	require.Equal(t, ids, input[:len(ids)], "caller-owned candidate ordering is untouched")
	for i := 1; i < len(rooms); i++ {
		require.Less(t, rooms[i-1].RoomID.String(), rooms[i].RoomID.String())
	}

	failure := errors.New("evaluator unavailable")
	service.Repository = membershipRepositoryFunc(func(_ context.Context, _ RoomMembershipQuery) ([]RoomMembership, error) {
		return nil, failure
	})
	rooms, err = service.Memberships(ctx, RoomMembershipQuery{ActorID: actor, RoomIDs: ids})
	require.ErrorIs(t, err, failure)
	require.Nil(t, rooms, "a failed verdict batch exposes no partial projection")
	_, err = service.Memberships(context.Background(), RoomMembershipQuery{RoomIDs: ids})
	require.ErrorIs(t, err, domain.ErrForbidden)
	_, err = service.Memberships(context.Background(), RoomMembershipQuery{ActorID: actor, RoomIDs: ids})
	require.ErrorIs(t, err, domain.ErrForbidden, "a supplied actor UUID cannot replace verified context")
	_, err = service.Memberships(ctx, RoomMembershipQuery{ActorID: uuid.New(), RoomIDs: ids})
	require.ErrorIs(t, err, domain.ErrForbidden, "query actor cannot impersonate another actor")
}

func TestNativeV01MembershipEmptyBatchReachesCheckedBoundary(t *testing.T) {
	actor := uuid.New()
	ctx := WithActor(context.Background(), ActorContext{Requester: actor, Effective: actor})
	failure := errors.New("authorization boundary unavailable")
	calls := 0
	service := NativeMembershipService{Repository: membershipRepositoryFunc(func(_ context.Context, query RoomMembershipQuery) ([]RoomMembership, error) {
		calls++
		require.Empty(t, query.RoomIDs)
		return nil, failure
	})}
	rooms, err := service.Memberships(ctx, RoomMembershipQuery{ActorID: actor, RoomIDs: []uuid.UUID{}})
	require.ErrorIs(t, err, failure)
	require.Nil(t, rooms)
	require.Equal(t, 1, calls)
}

func TestNativeV01MembershipKeepsJoinedSenderAcrossLazyPages(t *testing.T) {
	viewer, sender, roomID := uuid.New(), uuid.New(), uuid.New()
	ctx := WithActor(context.Background(), ActorContext{Requester: viewer, Effective: viewer})
	joined := true
	service := NativeMembershipService{Repository: membershipRepositoryFunc(func(_ context.Context, _ RoomMembershipQuery) ([]RoomMembership, error) {
		membership := "leave"
		if joined {
			membership = "join"
		}
		return []RoomMembership{{RoomID: roomID, Readable: true, Joined: true, IsConversation: true,
			Members: []RoomMember{{ActorID: viewer, Membership: "join"},
				{ActorID: sender, Membership: membership}}}}, nil
	})}
	query := RoomMembershipQuery{ActorID: viewer, RoomIDs: []uuid.UUID{roomID},
		Lazy: true, TimelineSenders: map[uuid.UUID][]uuid.UUID{roomID: {sender}}}
	pageN, err := service.Memberships(ctx, query)
	require.NoError(t, err)
	require.Equal(t, []RoomMember{{ActorID: sender, Membership: "join"}},
		membersExcept(pageN[0].Members, viewer))
	require.Empty(t, pageN[0].PowerLevels.Users, "an ordinary sender has no power exception")

	query.TimelineSenders = nil
	query.DeliveredMembers = map[uuid.UUID][]uuid.UUID{roomID: {viewer, sender}}
	pageN1, err := service.Memberships(ctx, query)
	require.NoError(t, err)
	require.Empty(t, membersExcept(pageN1[0].Members, viewer),
		"a joined sender absent from page N+1 receives no new membership or false leave")
	require.Empty(t, pageN1[0].PowerLevels.Users)

	joined = false
	withdrawn, err := service.Memberships(ctx, query)
	require.NoError(t, err)
	require.Equal(t, []RoomMember{{ActorID: sender, Membership: "leave"}},
		membersExcept(withdrawn[0].Members, viewer), "actual lost membership still clears the delivered join")
}

func membersExcept(members []RoomMember, actor uuid.UUID) []RoomMember {
	var out []RoomMember
	for _, member := range members {
		if member.ActorID != actor {
			out = append(out, member)
		}
	}
	return out
}

func TestNativeMembershipLazyStateKeepsFullPowersAndClearsOnlyLostMembers(t *testing.T) {
	actor, moderator, reader, removed, roomID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	room := RoomMembership{RoomID: roomID, Readable: true, Joined: true, IsConversation: true, Members: []RoomMember{
		{ActorID: actor, Membership: "join", Privileges: []string{"READ", "CREATE_MESSAGE"}},
		{ActorID: moderator, Membership: "join", Privileges: []string{"READ", "CREATE_MESSAGE", "DELETE_MESSAGE"}},
		{ActorID: reader, Membership: "join", Privileges: []string{"READ"}},
	}}
	query := RoomMembershipQuery{ActorID: actor, Lazy: true, RequestedMembers: []uuid.UUID{reader}, DeliveredMembers: map[uuid.UUID][]uuid.UUID{roomID: {moderator, removed}}}
	projected := projectNativeMembership(room, query)
	require.Equal(t, 3, projected.JoinedCount)
	require.Equal(t, map[uuid.UUID]int{moderator: 50}, projected.PowerLevels.Users)
	require.Zero(t, projected.PowerLevels.EventsDefault)
	require.Equal(t, 100, projected.PowerLevels.StateDefault)
	require.Equal(t, 50, projected.PowerLevels.Redact)
	require.Empty(t, projected.PowerLevels.Events, "redaction events inherit the room send threshold")
	members := map[uuid.UUID]RoomMember{}
	for _, member := range projected.Members {
		members[member.ActorID] = member
	}
	require.NotContains(t, members, moderator, "a current member outside the lazy set is not falsely cleared")
	require.Equal(t, RoomMember{ActorID: removed, Membership: "leave"}, members[removed])
	require.Contains(t, members, actor)
	require.Contains(t, members, reader)

	room.IsSpace = true
	room.Members[0].Privileges = []string{"READ"}
	room.Members[1].Privileges = []string{"READ", "DELETE_MESSAGE"}
	projected = projectNativeMembership(room, RoomMembershipQuery{ActorID: actor})
	require.Equal(t, 100, projected.PowerLevels.EventsDefault)
	require.Empty(t, projected.PowerLevels.Events)
	require.Equal(t, 50, projected.PowerLevels.Redact)
	require.Equal(t, map[uuid.UUID]int{actor: -1, moderator: 50}, projected.PowerLevels.Users)
	require.NotContains(t, projected.PowerLevels.Users, reader, "Space readers already cannot send at default 0")
}

func TestNativeMembershipUsesTheExplicitEffectiveActor(t *testing.T) {
	requester, effective, roomID := uuid.New(), uuid.New(), uuid.New()
	ctx := WithActor(context.Background(), ActorContext{Requester: requester, Effective: effective})
	calls := 0
	service := NativeMembershipService{Repository: membershipRepositoryFunc(func(_ context.Context, query RoomMembershipQuery) ([]RoomMembership, error) {
		calls++
		require.Equal(t, effective, query.ActorID)
		return []RoomMembership{{RoomID: roomID, Readable: true, Joined: true}}, nil
	})}
	query := RoomMembershipQuery{ActorID: effective, RoomIDs: []uuid.UUID{roomID}}
	_, err := service.Memberships(ctx, query)
	require.NoError(t, err)
	for _, actor := range []ActorContext{{Requester: requester}, {Effective: effective}} {
		_, err = service.Memberships(WithActor(ctx, actor), query)
		require.ErrorIs(t, err, domain.ErrForbidden, "both authenticated actor identities are required")
	}
	query.ActorID = requester
	_, err = service.Memberships(ctx, query)
	require.ErrorIs(t, err, domain.ErrForbidden, "requester is attribution, not a replacement for effective authority")
	require.Equal(t, 1, calls, "invalid actor pairs cannot reach the repository")
}

func TestNativeMembershipAnonymousViewHasPageSendersOnly(t *testing.T) {
	sender, hidden, roomID := uuid.New(), uuid.New(), uuid.New()
	query := RoomMembershipQuery{ActorID: entity.AnonymousActorID, RoomIDs: []uuid.UUID{roomID},
		Lazy: true, RequestedMembers: []uuid.UUID{hidden}, TimelineSenders: map[uuid.UUID][]uuid.UUID{roomID: {sender, entity.AnonymousActorID}},
		DeliveredMembers: map[uuid.UUID][]uuid.UUID{roomID: {hidden, entity.AnonymousActorID}}}
	service := NativeMembershipService{Repository: membershipRepositoryFunc(func(_ context.Context, _ RoomMembershipQuery) ([]RoomMembership, error) {
		return []RoomMembership{{RoomID: roomID, Readable: true, Members: []RoomMember{
			{ActorID: sender, Membership: "join", Privileges: []string{"READ", "CREATE_MESSAGE"}},
			{ActorID: hidden, Membership: "join", Privileges: []string{"READ", "DELETE_MESSAGE"}},
		}}}, nil
	})}
	ctx := WithActor(context.Background(), ActorContext{Anonymous: true})
	rooms, err := service.Memberships(ctx, query)
	require.NoError(t, err)
	require.Equal(t, []RoomMember{{ActorID: sender, Membership: "join"}}, rooms[0].Members)
	require.Empty(t, rooms[0].PowerLevels.Users)
	require.Equal(t, 1, rooms[0].JoinedCount)
	_, err = service.Memberships(context.Background(), query)
	require.ErrorIs(t, err, domain.ErrForbidden, "signed-out reads still require an explicit bound pair")
	actorID := uuid.New()
	_, err = service.Memberships(WithActor(context.Background(), ActorContext{Requester: actorID, Effective: actorID}), query)
	require.ErrorIs(t, err, domain.ErrForbidden, "an authenticated caller cannot substitute an anonymous viewer")
	query.ActorID = entity.RegisteredActorID
	_, err = service.Memberships(ctx, query)
	require.ErrorIs(t, err, domain.ErrForbidden, "no other audience can act as the anonymous viewer")
	denied := projectNativeMembership(RoomMembership{RoomID: roomID}, RoomMembershipQuery{
		ActorID: entity.AnonymousActorID, DeliveredMembers: map[uuid.UUID][]uuid.UUID{roomID: {sender}}})
	require.Empty(t, denied.Members, "lost READ never creates anonymous self membership")
}

func TestNativePrivilegePowerSignedMapping(t *testing.T) {
	for _, tc := range []struct {
		name         string
		privileges   []string
		conversation bool
		viewer       bool
		want         int
	}{
		{"reader", []string{"READ"}, false, true, -1},
		{"writer", []string{"READ", "CREATE_MESSAGE"}, false, true, 0},
		{"moderator", []string{"DELETE_MESSAGE"}, false, false, 50},
		{"messaging admin wins", []string{"DELETE_MESSAGE", "GRANT"}, true, false, 100},
		{"projected admin with deletion", []string{"GRANT", "DELETE_MESSAGE"}, false, false, 50},
		{"grant alone elsewhere", []string{"GRANT"}, false, false, 0},
		{"retired full control", []string{"FULL_CONTROL"}, true, false, 0},
		{"no viewer inference on other actors", []string{"READ"}, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, nativePrivilegePower(tc.privileges, tc.conversation, tc.viewer))
		})
	}
}

func TestNativeMembershipProjectedLazyRosterDoesNotInventDepartures(t *testing.T) {
	viewer, poster, moderator, elsewhere, roomID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	room := RoomMembership{RoomID: roomID, Readable: true, Joined: true, Members: []RoomMember{
		{ActorID: viewer, Membership: "join", Privileges: []string{"READ"}},
		{ActorID: moderator, Membership: "join", Privileges: []string{"DELETE_MESSAGE"}},
		{ActorID: poster, Membership: "join"},
	}}
	q := RoomMembershipQuery{ActorID: viewer, Lazy: true,
		TimelineSenders: map[uuid.UUID][]uuid.UUID{elsewhere: {poster}}, DeliveredMembers: map[uuid.UUID][]uuid.UUID{roomID: {elsewhere}}}
	lazy := projectNativeMembership(room, q)
	require.Equal(t, []RoomMember{{ActorID: viewer, Membership: "join", PowerLevel: -1}}, lazy.Members)
	require.Equal(t, map[uuid.UUID]int{viewer: -1, moderator: 50}, lazy.PowerLevels.Users)
	q.TimelineSenders[roomID] = []uuid.UUID{poster}
	lazy = projectNativeMembership(room, q)
	require.Equal(t, []RoomMember{{ActorID: poster, Membership: "join"}}, membersExcept(lazy.Members, viewer))
	q.Lazy = false
	require.Len(t, projectNativeMembership(room, q).Members, 3)
}
