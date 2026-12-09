package app

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// AccountDataQuery reads one account-data value of the verified actor: global when Room is nil, else scoped to a
// room the actor currently reads (CS §5). Account data is actor-owned, never device-owned.
type AccountDataQuery struct {
	Actor    uuid.UUID
	Room     *uuid.UUID
	WireType string
}

// AccountData returns the latest stored value; absent or undeclared data is domain.ErrNotFound, and a room-scoped
// read without current READ is domain.ErrForbidden.
func (s *NativeSyncService) AccountData(ctx context.Context, q AccountDataQuery) (SyncStateRecord, error) {
	return inSnapshot(ctx, s, func(ctx context.Context, r *reading) (SyncStateRecord, error) { return r.accountData(ctx, q) })
}

func (s *reading) accountData(ctx context.Context, q AccountDataQuery) (SyncStateRecord, error) {
	scope := q.Actor
	if q.Room != nil {
		rooms, err := s.Membership.Memberships(ctx, RoomMembershipQuery{ActorID: q.Actor, RoomIDs: []uuid.UUID{*q.Room}})
		if err != nil {
			return SyncStateRecord{}, fmt.Errorf("account data room: %w", err)
		}
		if len(rooms) == 0 || !rooms[0].Exists {
			return SyncStateRecord{}, domain.ErrNotFound
		}
		if !rooms[0].Readable {
			return SyncStateRecord{}, domain.ErrForbidden
		}
		scope = *q.Room
	}
	rec, ok, err := s.Stream.AccountData(ctx, q.Actor, scope, q.WireType)
	if err != nil {
		return SyncStateRecord{}, err
	}
	if !ok {
		return SyncStateRecord{}, domain.ErrNotFound
	}
	return rec, nil
}
