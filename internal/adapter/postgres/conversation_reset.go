package postgres

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

// ResetConversation makes the VC forget a direct chat and keeps the chat's messages: in the same transaction the VC
// posts one m.notice, which marks where its memory now starts.
func (s *Store) ResetConversation(ctx context.Context, room uuid.UUID) error {
	return mapErr(s.writeScopeMessage(ctx, func(ctx context.Context, bound *BoundStore) error {
		agent, err := bound.q.ResetConversationContext(ctx, room)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrForbidden
		}
		if err != nil {
			return err
		}
		if err := bound.q.CancelConversationInvocations(ctx, room); err != nil {
			return err
		}
		if err := bound.q.DeleteConversationReplyContexts(ctx, room); err != nil {
			return err
		}
		_, payload, err := kind.PrepareNativeMessage(kind.NativeMessageIntent{Action: "send", Body: app.ConversationResetNotice, TextType: "notice"})
		if err != nil {
			return err
		}
		notice, err := bound.q.InsertNativeMessage(ctx, sqlc.InsertNativeMessageParams{Room: room, EventKind: "text", Payload: payload, Sender: &agent})
		if err != nil {
			return err
		}
		return bound.q.RecordNativeMessageText(ctx, sqlc.RecordNativeMessageTextParams{Room: room, OriginMs: notice.OriginServerTs})
	}))
}
