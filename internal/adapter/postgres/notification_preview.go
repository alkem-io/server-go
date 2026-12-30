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

func (r *notificationRepo) NotificationPreview(ctx context.Context, event kind.OutboxEvent, origin, purpose string, after uuid.UUID, first int) ([]app.NotificationPreviewRecipient, bool, error) {
	var hasNext bool
	recipients, err := readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) ([]app.NotificationPreviewRecipient, error) {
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
		// app.CollectPage decides the recipients in spans of the candidates after the cursor, whoever may read the source; each
		// round starts after the last candidate the round before read, a reader or not, muted or not, and that position never
		// leaves the round.
		position, now := &after, time.Now()
		page, next, err := app.CollectPage(ctx, first, func(ctx context.Context, span int) (app.RoundRead[app.NotificationPreviewRecipient], error) {
			read := &recipientSpan{After: position, Limit: new(int32(span))} // #nosec G115 -- a span is the page size plus one, doubled after each full round.
			rows, plans, err := bound.notificationDecisions(ctx, event, origin, now, false, purpose, read)
			position = read.After
			return app.RoundRead[app.NotificationPreviewRecipient]{Rows: previewRecipients(rows, plans, purpose), Read: read.candidates}, err
		})
		switch {
		case errors.Is(err, domain.ErrKindUnbound):
			return nil, domain.ErrInvalid
		case errors.Is(err, kind.ErrNotificationSourceRemoved), errors.Is(err, kind.ErrNotificationSenderErased):
			return nil, nil
		}
		hasNext = next
		return page, err
	})
	return recipients, hasNext, err
}

// recipientSpan narrows a decision read to the first Limit candidates after After, in UUID order; the read returns every
// candidate, with whether it may read the source. read moves After to the last candidate the read returned, before muting
// drops any, and counts the candidates. The zero span is every recipient (intake).
type recipientSpan struct {
	After      *uuid.UUID
	Limit      *int32
	candidates int
}

func (s *recipientSpan) read(rows []sqlc.NotificationRecipientDecisionsRow) {
	if s.Limit == nil || len(rows) == 0 {
		return
	}
	for i, row := range rows {
		if i == 0 || row.RecipientID != rows[i-1].RecipientID {
			s.candidates++
		}
	}
	last := rows[len(rows)-1].RecipientID // muting deletes rows in place
	s.After = &last
}

func previewRecipients(rows []sqlc.NotificationRecipientDecisionsRow, plans map[uuid.UUID]notificationPurposePlan, purpose string) []app.NotificationPreviewRecipient {
	// Intake already returns UUID-ordered rows. A recipient's purposes must be
	// considered together, including immediate notices that supersede a digest,
	// before the requested purpose narrows what is left.
	start := 0
	var recipients []app.NotificationPreviewRecipient
	for start < len(rows) {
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
