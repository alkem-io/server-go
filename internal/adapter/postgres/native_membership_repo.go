package postgres

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// NativeRosterRoom identifies which rooms use the messaging-admin privilege.
type NativeRosterRoom struct {
	Room      uuid.UUID
	Messaging bool
}

// NativeRosterHolder is a concrete credential-backed exception returned by the evaluator.
type NativeRosterHolder struct {
	Room, Actor uuid.UUID
	Privilege   string
}

type NativeRosterHolders func(context.Context, *BoundStore, []NativeRosterRoom) ([]NativeRosterHolder, error)

func ReadNativeRosterHolders(ctx context.Context, bound *BoundStore, rooms []NativeRosterRoom) ([]NativeRosterHolder, error) {
	args := sqlc.ReadNativeRosterHoldersParams{RoomIds: make([]uuid.UUID, 0, len(rooms))}
	for _, room := range rooms {
		args.RoomIds = append(args.RoomIds, room.Room)
		if room.Messaging {
			args.MessagingRooms = append(args.MessagingRooms, room.Room)
		}
	}
	rows, err := bound.q.ReadNativeRosterHolders(ctx, args)
	if err != nil {
		return nil, mapErr(err)
	}
	out := make([]NativeRosterHolder, 0, len(rows))
	for _, row := range rows {
		out = append(out, NativeRosterHolder{Room: row.RoomID, Actor: row.ActorID, Privilege: row.Privilege})
	}
	return out, nil
}

// WithNativeRoster composes the roster readers for Matrix without altering the general Store.
func (s *Store) WithNativeRoster(holders NativeRosterHolders) *Store {
	configured := *s
	configured.nativeRosterHolders = holders
	return &configured
}

func (s *Store) Memberships(ctx context.Context, query app.RoomMembershipQuery) ([]app.RoomMembership, error) {
	if query.ActorID == uuid.Nil || query.ActorID != app.VerdictActor(ctx) {
		return nil, domain.ErrForbidden
	}
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.RoomMembership, error) {
		return readNativeRoster(ctx, bound, query, nil)
	})
}

// Sync requests public verdicts on rooms already READ-admitted in the same snapshot.
func readNativeRoster(ctx context.Context, bound *BoundStore, query app.RoomMembershipQuery, worldReadable map[uuid.UUID]bool) ([]app.RoomMembership, error) {
	if bound.nativeRosterHolders == nil {
		return nil, domain.ErrKindUnbound
	}
	anonymous := query.ActorID == entity.AnonymousActorID
	rooms, err := bound.q.NativeRosterRooms(ctx, sqlc.NativeRosterRoomsParams{RoomIds: query.RoomIDs, SpaceTypes: bound.registry.matrixSpaceTypes,
		Anonymous: anonymous, ReadChecked: worldReadable != nil, WorldReadable: worldReadable != nil})
	if err != nil {
		return nil, fmt.Errorf("read native roster verdicts: %w", mapErr(err))
	}
	if worldReadable != nil {
		for _, room := range rooms {
			worldReadable[room.ID] = room.WorldReadable
		}
	}
	data := nativeRosterData{
		rooms: make([]app.RoomMembership, len(rooms)), indices: make(map[uuid.UUID]int, len(rooms)),
		members: make(map[uuid.UUID]map[uuid.UUID]app.RoomMember, len(rooms)),
	}
	candidateArgs, holderRooms := data.admitRooms(rooms, query, anonymous)
	candidates, err := bound.q.NativeRosterCandidates(ctx, candidateArgs)
	if err != nil {
		return nil, fmt.Errorf("read native roster candidates: %w", mapErr(err))
	}
	for _, candidate := range candidates {
		member := app.RoomMember{ActorID: candidate.ActorID, Membership: candidate.Membership}
		if candidate.ActorID == query.ActorID {
			i := data.indices[candidate.RoomID]
			data.rooms[i].Joined = candidate.Membership == "join"
			member.Privileges = rooms[i].Privileges
			data.members[candidate.RoomID][candidate.ActorID] = member
			continue
		}
		if _, exists := data.members[candidate.RoomID][candidate.ActorID]; !exists {
			data.members[candidate.RoomID][candidate.ActorID] = member
		}
	}
	if len(holderRooms) > 0 {
		holders, err := bound.nativeRosterHolders(ctx, bound, holderRooms)
		if err != nil {
			return nil, fmt.Errorf("read native roster holders: %w", err)
		}
		data.mergeHolders(holders, query.ActorID)
	}
	for i := range data.rooms {
		for _, member := range data.members[data.rooms[i].RoomID] {
			data.rooms[i].Members = append(data.rooms[i].Members, member)
		}
	}
	return data.rooms, nil
}

type nativeRosterData struct {
	rooms   []app.RoomMembership
	indices map[uuid.UUID]int
	members map[uuid.UUID]map[uuid.UUID]app.RoomMember
}

func (d nativeRosterData) admitRooms(rows []sqlc.NativeRosterRoomsRow, query app.RoomMembershipQuery, anonymous bool) (sqlc.NativeRosterCandidatesParams, []NativeRosterRoom) {
	var params sqlc.NativeRosterCandidatesParams
	var holderRooms []NativeRosterRoom
	for i, r := range rows {
		readable := slices.Contains(r.Privileges, "READ")
		d.rooms[i] = app.RoomMembership{RoomID: r.ID, Exists: true, Readable: readable, IsSpace: r.RIsSpace,
			IsConversation: r.RIsConversation, IsDirect: r.RIsDirect}
		if !readable {
			continue
		}
		d.indices[r.ID] = i
		d.members[r.ID] = make(map[uuid.UUID]app.RoomMember)
		if !anonymous {
			if !r.RIsConversation {
				d.rooms[i].Joined = true
				d.members[r.ID][query.ActorID] = app.RoomMember{ActorID: query.ActorID, Membership: "join", Privileges: r.Privileges}
			}
			if r.RHasTimeline {
				holderRooms = append(holderRooms, NativeRosterRoom{Room: r.ID, Messaging: r.RIsConversation})
			}
		}
		switch {
		case r.RIsConversation:
			params.ConversationRooms = append(params.ConversationRooms, r.ID)
		case r.RHasTimeline && !query.LazyRoom(r.ID) && !anonymous:
			params.ProjectedRooms = append(params.ProjectedRooms, r.ID)
		case r.RHasTimeline:
			senders := query.TimelineSenders[r.ID]
			for _, sender := range senders {
				params.ObservedRooms = append(params.ObservedRooms, r.ID)
				params.ObservedSenders = append(params.ObservedSenders, sender)
			}
		}
	}
	return params, holderRooms
}

func (d nativeRosterData) mergeHolders(holders []NativeRosterHolder, viewer uuid.UUID) {
	for _, holder := range holders {
		i, allowed := d.indices[holder.Room]
		if !allowed || holder.Actor == viewer {
			continue
		}
		room := d.rooms[i]
		if holder.Privilege != "DELETE_MESSAGE" && (!room.IsConversation || holder.Privilege != "GRANT") {
			continue
		}
		member, found := d.members[holder.Room][holder.Actor]
		if !found {
			if room.IsConversation {
				continue
			}
			member = app.RoomMember{ActorID: holder.Actor, Membership: "join"}
		}
		member.Privileges = append(member.Privileges, holder.Privilege)
		d.members[holder.Room][holder.Actor] = member
	}
}
