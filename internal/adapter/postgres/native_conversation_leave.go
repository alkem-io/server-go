package postgres

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

var _ app.NativeConversationLeaveRepository = (*Store)(nil)

func (s *Store) LeaveNativeConversation(ctx context.Context, room uuid.UUID) error {
	return mapErr(s.writeRoomMessage(ctx, func(ctx context.Context, bound *BoundStore) error {
		removed, err := bound.q.LeaveNativeConversation(ctx, room)
		if err != nil {
			return err
		}
		if removed == 0 {
			return domain.ErrForbidden
		}
		return bound.recordConversationMembership(ctx, room, app.VerdictActor(ctx), "leave")
	}))
}

func (s *BoundStore) recordConversationMembership(ctx context.Context, room, member uuid.UUID, membership string) error {
	type refs struct {
		Actors   []uuid.UUID `json:"actors"`
		Subjects []uuid.UUID `json:"subjects"`
	}
	payload, err := json.Marshal(struct {
		Membership string `json:"membership"`
		Refs       refs   `json:"refs"`
	}{membership, refs{Actors: []uuid.UUID{member}, Subjects: []uuid.UUID{}}})
	if err != nil {
		return err
	}
	recorded, err := s.q.RecordNativeConversationDeparture(ctx, sqlc.RecordNativeConversationDepartureParams{
		RoomID: room, Member: member, Payload: payload,
	})
	if err == nil && recorded == 0 {
		return domain.ErrKindUnbound
	}
	return err
}
