package postgres

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

func (r *notificationRepo) NotificationPreview(ctx context.Context, event kind.OutboxEvent, origin, purpose string, after uuid.UUID, limit int) ([]app.NotificationPreviewRecipient, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) ([]app.NotificationPreviewRecipient, error) {
		actor := app.VerdictActor(ctx)
		allowed, err := bound.Credentials().HasPrivilege(ctx, actor, entity.PlatformID, credential.PrivilegePlatformSettingsAdmin())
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
		allowed, err = bound.Credentials().HasPrivilege(ctx, actor, event.AggregateID, credential.PrivilegeRead())
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, domain.ErrNotFound
		}
		rows, plans, err := bound.notificationDecisions(ctx, event, origin, time.Now(), false, purpose)
		switch {
		case errors.Is(err, domain.ErrKindUnbound):
			return nil, domain.ErrInvalid
		case errors.Is(err, kind.ErrNotificationSourceRemoved), errors.Is(err, kind.ErrNotificationSenderErased):
			return nil, nil
		case err != nil:
			return nil, err
		}
		return previewRecipients(rows, plans, purpose, after, limit), nil
	})
}

func previewRecipients(rows []sqlc.NotificationRecipientDecisionsRow, plans map[uuid.UUID]notificationPurposePlan, purpose string, after uuid.UUID, limit int) []app.NotificationPreviewRecipient {
	// Intake already returns UUID-ordered rows. A recipient's purposes must be
	// considered together, including immediate notices that supersede a digest,
	// before the requested purpose narrows what is left.
	start := sort.Search(len(rows), func(i int) bool { return bytes.Compare(rows[i].RecipientID[:], after[:]) > 0 })
	recipients := make([]app.NotificationPreviewRecipient, 0, min(limit, len(rows)-start))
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
