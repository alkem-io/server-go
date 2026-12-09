package postgres

import (
	"context"
	"time"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) AuditEntriesPage(ctx context.Context, q app.AuditQuery) (bool, int, []app.AuditEntry, error) {
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.AuditEntriesPageRow, error) {
		return bound.q.AuditEntriesPage(ctx, sqlc.AuditEntriesPageParams{Subject: q.Subject, Initiator: q.Initiator, Category: q.Category,
			FromAt: q.From, ToAt: q.To, AfterCreated: q.AfterCreated, AfterID: q.AfterID, PageSize: q.Limit})
	})
	if err != nil || len(rows) == 0 {
		return false, 0, nil, mapErr(err)
	}
	var entries []app.AuditEntry
	for _, r := range rows {
		if r.ID != nil {
			entries = append(entries, app.AuditEntry{ID: *r.ID, Category: *r.Category, Action: *r.Action, Initiator: r.InitiatorID,
				EffectiveActor: r.EffectiveActorID, Subject: r.SubjectID, Correlation: r.CorrelationID, InitiatorRole: r.InitiatorRole,
				Outcome: r.Outcome, Payload: r.Payload, CreatedAt: *r.CreatedAt, MaskKeys: r.PiiKeys})
		}
	}
	return rows[0].Allowed, int(rows[0].Total), entries, nil
}

func (s *Store) AuditAggregate(ctx context.Context, category *string, since time.Time) (bool, app.AuditSummary, error) {
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.AuditEntriesPageRow, error) {
		return bound.q.AuditEntriesPage(ctx, sqlc.AuditEntriesPageParams{Category: category, FromAt: &since, AggregateOnly: true})
	})
	var summary app.AuditSummary
	if err != nil || len(rows) == 0 || !rows[0].Allowed {
		return false, summary, mapErr(err)
	}
	for _, row := range rows {
		if row.Category == nil {
			summary.Entries, summary.UniqueSubjects = int(row.EntryCount), int(row.UniqueSubjects)
		} else {
			summary.Groups = append(summary.Groups, app.AuditGroup{Category: *row.Category, Day: *row.CreatedAt,
				InitiatorRole: row.InitiatorRole, Outcome: row.Outcome, Count: int(row.EntryCount)})
		}
	}
	return true, summary, nil
}
