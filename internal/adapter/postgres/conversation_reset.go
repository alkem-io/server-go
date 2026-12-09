package postgres

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) ResetConversation(ctx context.Context, room uuid.UUID) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		if _, err := bound.q.ResetConversationContext(ctx, room); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrForbidden
			}
			return err
		}
		if err := bound.q.CancelConversationInvocations(ctx, room); err != nil {
			return err
		}
		if err := bound.q.DeleteConversationReplyContexts(ctx, room); err != nil {
			return err
		}
		removed, err := bound.q.ClearConversationTimeline(ctx, room)
		if err != nil {
			return err
		}
		if len(removed.Locators) > 0 {
			if err := bound.q.RetireUnusedMatrixMedia(ctx, sqlc.RetireUnusedMatrixMediaParams{Room: room, Locators: removed.Locators}); err != nil {
				return err
			}
			if err := bound.releaseOwnerFiles(ctx, room, removed.Files...); err != nil {
				return err
			}
		}
		if err := bound.q.ResetConversationRoomSummary(ctx, sqlc.ResetConversationRoomSummaryParams{
			Room: room, Counted: removed.Counted, LastOriginMs: removed.LastOriginMs,
		}); err != nil {
			return err
		}
		if err := bound.q.ConversationMembershipChanged(ctx, room); err != nil {
			return err
		}
		return bound.q.NotifyConversationUpdate(ctx, sqlc.NotifyConversationUpdateParams{RoomID: room, WakeChannel: pgscope.NativeStreamChannel})
	})
}
