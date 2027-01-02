package app

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

type NotificationPreviewRecipient struct {
	ID                 uuid.UUID
	Email, InApp, Push bool
}

type NotificationPreviewPage struct {
	Recipients []NotificationPreviewRecipient
	NextCursor *string
}

func (s *NotificationService) Preview(ctx context.Context, source, purpose string, entity uuid.UUID, fields map[string]any, trigger *uuid.UUID, first int, after *string) (NotificationPreviewPage, error) {
	out := NotificationPreviewPage{}
	if _, err := clampPage(&first, notificationPreviewPageLimit); err != nil {
		return out, err
	}
	if trigger != nil {
		attribution, _ := fields["attribution"].(map[string]any)
		if effective, set := attribution["effective"]; set && effective != trigger.String() {
			return out, domain.ErrInvalid
		}
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return out, domain.ErrInvalid
	}
	position, err := mcpPosition[uuid.UUID](ctx, s.PreviewCursorKey, after, []any{"notificationRecipients", source, purpose, entity, trigger, json.RawMessage(raw)})
	if err != nil {
		return out, err
	}
	rows, hasNext, err := s.Repo.NotificationPreview(ctx, kind.OutboxEvent{Kind: source, AggregateID: entity, Payload: raw}, s.Origin, purpose, position.After, first)
	if err != nil {
		return out, err
	}
	if hasNext { // the cursor is the last recipient served
		position.After = rows[len(rows)-1].ID
		out.NextCursor = position.encode()
	}
	out.Recipients = rows
	return out, nil
}
