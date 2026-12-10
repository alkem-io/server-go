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
	limit, err := clampFirst(first)
	if err != nil {
		return out, err
	}
	for _, field := range []string{"mentioned_actor_ids", "affected_actor_ids"} {
		if ids, ok := fields[field].([]any); ok && len(ids) > pageMax {
			return out, domain.ErrInvalid
		}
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
	rows, err := s.Repo.NotificationPreview(ctx, kind.OutboxEvent{Kind: source, AggregateID: entity, Payload: raw}, s.Origin, purpose, position.After, int(limit))
	if err != nil {
		return out, err
	}
	if len(rows) > first {
		position.After = rows[first-1].ID
		out.NextCursor = position.encode()
		rows = rows[:first]
	}
	out.Recipients = rows
	return out, nil
}
