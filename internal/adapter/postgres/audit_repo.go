package postgres

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/audit"
)

type auditRepo struct{ s *Store }

func (r *auditRepo) BeginIntent(ctx context.Context, e *audit.Write) error {
	return writeOnly(ctx, r.s, func(ctx context.Context, bound *BoundStore) error {
		payload, err := admitAudit(ctx, bound.q, e, audit.OutcomeRequested)
		if err != nil {
			return err
		}
		role := string(e.InitiatorRole)
		actor := app.ActorFrom(ctx)
		row, err := bound.q.BeginAuditIntent(ctx, sqlc.BeginAuditIntentParams{
			Category: string(e.Category), Action: e.Action, SubjectID: e.SubjectID,
			InitiatorID: actor.Requester, EffectiveActorID: actor.Effective,
			InitiatorRole: &role, Payload: payload,
		})
		if err != nil {
			return mapErr(err)
		}
		e.ID, e.CorrelationID, e.CreatedAt, e.Outcome = row.ID, &row.ID, row.CreatedAt, audit.OutcomeRequested
		return nil
	})
}

func (r *auditRepo) Append(ctx context.Context, e *audit.Write) error {
	return writeOnly(ctx, r.s, func(ctx context.Context, bound *BoundStore) error {
		actor := app.ActorFrom(ctx)
		requester := actor.Requester
		if e.Initiator != nil {
			requester = *e.Initiator
		}
		return appendAudit(ctx, bound.q, e, app.ActingIdentity{Requester: requester, Effective: actor.Effective})
	})
}

func (r *auditRepo) FindByID(ctx context.Context, id uuid.UUID) (*audit.Entry, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (*audit.Entry, error) {
		row, err := bound.q.AuditEntryByID(ctx, id)
		if err != nil {
			return nil, mapErr(err)
		}
		return auditEntry(row), nil
	})
}

func (r *auditRepo) FindCorrelated(ctx context.Context, subject uuid.UUID, category audit.Category, correlation uuid.UUID) (*audit.Entry, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (*audit.Entry, error) {
		row, err := bound.q.AuditFirstCorrelated(ctx, sqlc.AuditFirstCorrelatedParams{
			Subject: subject, Category: string(category), Correlation: correlation,
		})
		if err != nil {
			return nil, mapErr(err)
		}
		return auditEntry(row), nil
	})
}

func (r *auditRepo) FindLatestEmailChangeSettlement(ctx context.Context, subject uuid.UUID) (*audit.Entry, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (*audit.Entry, error) {
		row, err := bound.q.AuditLatestEmailChangeSettlement(ctx, &subject)
		if err != nil {
			return nil, mapErr(err)
		}
		return auditEntry(row), nil
	})
}

func auditEntry(row sqlc.AuditEntry) *audit.Entry {
	e := &audit.Entry{Write: audit.Write{ID: row.ID, Category: audit.Category(row.Category), Action: row.Action,
		SubjectID: row.SubjectID, CorrelationID: row.CorrelationID,
		Payload: row.Payload, CreatedAt: row.CreatedAt}, InitiatorID: row.InitiatorID}
	if row.EffectiveActorID != nil {
		e.EffectiveActorID = *row.EffectiveActorID
	}
	if row.InitiatorRole != nil {
		e.InitiatorRole = audit.InitiatorRole(*row.InitiatorRole)
	}
	if row.Outcome != nil {
		e.Outcome = audit.Outcome(*row.Outcome)
	}
	return e
}

func (r *auditRepo) HasOutcome(ctx context.Context, category audit.Category, action string, correlation uuid.UUID, outcome audit.Outcome) (bool, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		present, err := bound.q.AuditHasOutcome(ctx, sqlc.AuditHasOutcomeParams{
			Category: string(category), Action: action, Correlation: correlation, Outcome: string(outcome),
		})
		return present, mapErr(err)
	})
}

func (r *auditRepo) AuthorisingRole(ctx context.Context, subject *uuid.UUID, owners ...string) (audit.InitiatorRole, error) {
	actor := app.ActorFrom(ctx).Effective
	if len(owners) == 0 || (subject != nil && *subject == actor) {
		return "", nil
	}
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (audit.InitiatorRole, error) {
		role, err := bound.q.AuditHeldPlatformRole(ctx, sqlc.AuditHeldPlatformRoleParams{Actor: actor, Owners: owners})
		if err != nil || role == "" {
			return "", mapErr(err)
		}
		return audit.InitiatorRole("platform_" + strings.ReplaceAll(role, "-", "_")), nil
	})
}

// appendAudit is the single audit-insert implementation, shared by the pool
// path and the in-transaction provisioning paths (atomicity).
func appendAudit(ctx context.Context, q *sqlc.Queries, e *audit.Write, actor app.ActingIdentity) error {
	payload, err := admitAudit(ctx, q, e, e.Outcome)
	if err != nil {
		return err
	}
	return insertAudit(ctx, q, e, actor, payload, nil)
}

func insertAudit(ctx context.Context, q *sqlc.Queries, e *audit.Write, actor app.ActingIdentity, payload json.RawMessage, fixedID *uuid.UUID) error {
	role := string(e.InitiatorRole)
	outcome := string(e.Outcome)
	row, err := q.AppendAuditEntry(ctx, sqlc.AppendAuditEntryParams{
		FixedID:          fixedID,
		Category:         string(e.Category),
		Action:           e.Action,
		SubjectID:        e.SubjectID,
		InitiatorID:      actor.Requester,
		EffectiveActorID: actor.Effective,
		InitiatorRole:    &role,
		Outcome:          &outcome,
		CorrelationID:    e.CorrelationID,
		Payload:          payload,
	})
	if err != nil {
		return mapErr(err)
	}
	e.ID = row.ID
	e.CreatedAt = row.CreatedAt
	return nil
}

func (r *auditRepo) FindBySubject(ctx context.Context, subjectID uuid.UUID, category audit.Category, before *time.Time, limit int32) ([]*audit.Entry, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) ([]*audit.Entry, error) {
		rows, err := bound.q.GetAuditBySubject(ctx, sqlc.GetAuditBySubjectParams{
			Subject: &subjectID, Category: string(category), Before: before, Limit: limit,
		})
		if err != nil {
			return nil, mapErr(err)
		}
		out := make([]*audit.Entry, len(rows))
		for i, row := range rows {
			out[i] = auditEntry(row)
		}
		return out, nil
	})
}
