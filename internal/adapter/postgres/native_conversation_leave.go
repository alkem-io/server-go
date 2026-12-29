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

// clearConversationMute removes the leaver's mute tag from its own tags of the room.
func (s *BoundStore) clearConversationMute(ctx context.Context, room, member uuid.UUID) error {
	_, err := rewriteStoredJSONRow(ctx, func(ctx context.Context) ([]byte, error) {
		return s.q.MatrixMemberRoomTags(ctx, sqlc.MatrixMemberRoomTagsParams{Member: member, Room: room})
	}, func(value map[string]json.RawMessage) (bool, error) {
		var tags map[string]json.RawMessage
		if value["tags"] == nil {
			return false, nil
		}
		if err := json.Unmarshal(value["tags"], &tags); err != nil {
			return false, err
		}
		if _, muted := tags[app.MatrixMutedTag]; !muted {
			return false, nil
		}
		delete(tags, app.MatrixMutedTag)
		var err error
		value["tags"], err = json.Marshal(tags)
		return true, err
	}, func(ctx context.Context, observed, next []byte) (int64, error) {
		return s.q.ReplaceMatrixMemberRoomTags(ctx, sqlc.ReplaceMatrixMemberRoomTagsParams{Room: room, Member: member, Observed: observed, Value: next})
	})
	return err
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
