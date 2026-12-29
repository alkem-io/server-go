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
		member := app.VerdictActor(ctx)
		if err := bound.clearConversationMute(ctx, room, member); err != nil {
			return err
		}
		bound.recordAccessChange(accessActor, member)
		return bound.recordConversationMembership(ctx, room, member, "leave")
	}))
}

// clearConversationMute ends the member's notification level of the room: the mute and either room rule (#375, #450).
func (s *BoundStore) clearConversationMute(ctx context.Context, room, member uuid.UUID) error {
	for _, tag := range []string{app.MatrixMutedTag, app.MatrixMentionsOnlyTag, app.MatrixAllMessagesTag} {
		if err := s.q.RemoveMatrixMemberRoomTag(ctx, sqlc.RemoveMatrixMemberRoomTagParams{Room: room, Member: member, Tag: tag}); err != nil {
			return err
		}
	}
	return nil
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
	recorded, err := s.q.RecordNativeConversationMembership(ctx, sqlc.RecordNativeConversationMembershipParams{
		RoomID: room, Member: member, Payload: payload,
	})
	if err == nil && recorded == 0 {
		return domain.ErrKindUnbound
	}
	return err
}
