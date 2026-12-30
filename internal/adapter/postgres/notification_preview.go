package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

func (r *notificationRepo) NotificationPreview(ctx context.Context, event kind.OutboxEvent, origin, purpose string, after uuid.UUID, limit int) ([]app.NotificationPreviewRecipient, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) ([]app.NotificationPreviewRecipient, error) {
		actor := app.VerdictActor(ctx)
		allowed, err := bound.Credentials().HasPrivilege(ctx, actor, entity.PlatformID, "PLATFORM_SETTINGS_ADMIN")
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, domain.ErrForbidden
		}
		namespace, name, ok := strings.Cut(event.Kind, ".")
		if !ok || event.AggregateID == uuid.Nil || bound.schemas.Validate(namespace, name, event.Payload) != nil {
			return nil, domain.ErrInvalid
		}
		allowed, err = bound.Credentials().HasPrivilege(ctx, actor, event.AggregateID, "READ")
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, domain.ErrNotFound
		}
		// The recipients are decided in spans of those after the cursor that read the source, the first as many as the
		// page and each next twice the last, until the page's recipients survive the channel choice or none is left.
		span, now := &recipientSpan{After: &after, Limit: new(int32(limit))}, time.Now() // #nosec G115 -- limit is a clamped page size.
		var recipients []app.NotificationPreviewRecipient
		for {
			rows, plans, err := bound.notificationDecisions(ctx, event, origin, now, false, purpose, span)
			switch {
			case errors.Is(err, domain.ErrKindUnbound):
				return nil, domain.ErrInvalid
			case errors.Is(err, kind.ErrNotificationSourceRemoved), errors.Is(err, kind.ErrNotificationSenderErased):
				return nil, nil
			case err != nil:
				return nil, err
			}
			recipients = append(recipients, previewRecipients(rows, plans, purpose, limit-len(recipients))...)
			if len(recipients) == limit || !span.more {
				return recipients, nil
			}
			*span.Limit *= 2
		}
	})
}

// recipientSpan narrows a decision read to the first Limit recipients after After that read the source, in UUID order.
// read moves After to the last recipient the read returned, before muting drops any, and keeps whether they filled the
// span, so more may follow. The zero span is every recipient (intake).
type recipientSpan struct {
	After *uuid.UUID
	Limit *int32
	more  bool
}

func (s *recipientSpan) read(rows []sqlc.NotificationRecipientDecisionsRow) {
	if s.Limit == nil || len(rows) == 0 {
		s.more = false
		return
	}
	var found int32
	for i, row := range rows {
		if i == 0 || row.RecipientID != rows[i-1].RecipientID {
			found++
		}
	}
	last := rows[len(rows)-1].RecipientID // muting deletes rows in place
	s.After, s.more = &last, found == *s.Limit
}

func previewRecipients(rows []sqlc.NotificationRecipientDecisionsRow, plans map[uuid.UUID]notificationPurposePlan, purpose string, limit int) []app.NotificationPreviewRecipient {
	// Intake already returns UUID-ordered rows. A recipient's purposes must be
	// considered together, including immediate notices that supersede a digest,
	// before the requested purpose narrows what is left.
	start := 0
	recipients := make([]app.NotificationPreviewRecipient, 0, min(limit, len(rows)))
	for len(recipients) < limit && start < len(rows) {
		id := rows[start].RecipientID
		end := start + 1
		for end < len(rows) && rows[end].RecipientID == id {
			end++
		}
		targets := notificationTargets(rows[start:end], plans)
		if purpose != "" {
			targets = slices.DeleteFunc(targets, func(target notificationTarget) bool { return target.row.Purpose != purpose })
		}
		recipient := previewChannels(id, targets, plans)
		if recipient.Email || recipient.InApp || recipient.Push {
			recipients = append(recipients, recipient)
		}
		start = end
	}
	return recipients
}

func previewChannels(id uuid.UUID, targets []notificationTarget, plans map[uuid.UUID]notificationPurposePlan) app.NotificationPreviewRecipient {
	recipient := app.NotificationPreviewRecipient{ID: id}
	for _, target := range targets {
		row := target.row
		plan := plans[row.PurposeID]
		// A digest has no immediate renderer; a deferred channel is still eligible.
		if plan.render == nil && plan.Debounce[target.channel].Mode != "digest" {
			continue
		}
		switch target.channel {
		case "email":
			recipient.Email = true
		case "inapp":
			recipient.InApp = true
		case "push":
			recipient.Push = recipient.Push || row.Remaining > 0 || plan.Debounce["push"].Mode == "digest"
		}
	}
	return recipient
}
