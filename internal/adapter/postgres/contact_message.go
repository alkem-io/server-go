package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type contactMessageTx struct{ *transaction }

// WithContactTx runs one sendContactMessage write transaction through the message writers' one scope-timestamp
// rerun (writeScopeMessage); its fact goes through the shared Enqueue.
func (s *Store) WithContactTx(ctx context.Context, apply func(context.Context, app.ContactMessageTx) error) error {
	return mapErr(s.writeScopeMessage(ctx, func(ctx context.Context, bound *BoundStore) error {
		return apply(ctx, contactMessageTx{&transaction{BoundStore: bound}})
	}))
}

// ContactAdmission refuses a recipient the bound actor does not face as not found (no row) and one whose kind's gating
// privilege it lacks as forbidden.
func (t contactMessageTx) ContactAdmission(ctx context.Context, recipient uuid.UUID, privileges map[string]string) error {
	params := sqlc.ContactMessageAdmissionParams{Recipient: recipient}
	for kind, privilege := range privileges {
		params.Kinds, params.Privileges = append(params.Kinds, kind), append(params.Privileges, privilege)
	}
	allowed, err := t.q.ContactMessageAdmission(ctx, params)
	if err == nil && !allowed {
		err = fmt.Errorf("contact %s: %w", recipient, domain.ErrForbidden)
	}
	return mapErr(err)
}

func (t contactMessageTx) ActorFacts(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]app.ActorFact, error) {
	return t.MembershipRoles().ActorFacts(ctx, ids)
}

// InsertContactMessage refuses the sender's send past legacy's allowance of 20 per rolling 60 minutes
// (S:domain/communication/communication/message.send.allowance.service.ts:5-6), counted from its own rows.
func (t contactMessageTx) InsertContactMessage(ctx context.Context, recipient, sender uuid.UUID, payload json.RawMessage) (uuid.UUID, error) {
	owned, err := ownTexts(ctx, t.BoundStore, recipient, payload)
	if err != nil {
		return uuid.Nil, err
	}
	const windowMinutes, sendLimit = 60, 20
	id, err := t.q.InsertContactMessage(ctx, sqlc.InsertContactMessageParams{Recipient: recipient, Sender: sender, Payload: owned[0],
		WindowMinutes: windowMinutes, SendLimit: sendLimit})
	if errors.Is(err, pgx.ErrNoRows) {
		return id, &app.MessageBudgetRefusal{Code: app.ErrMessageSendLimit.Code, Message: fmt.Sprintf(
			"message send limit reached: %d or more messages sent in the last %d minutes, maximum is %d", sendLimit, windowMinutes, sendLimit)}
	}
	return id, mapErr(err)
}
