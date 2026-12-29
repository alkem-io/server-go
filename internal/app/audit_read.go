package app

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// AuditQuery is auditEntries' filters and keyset position; a nil filter is absent.
type AuditQuery struct {
	Subject, Initiator, AfterID *uuid.UUID
	Category                    *string
	From, To, AfterCreated      *time.Time
	Limit                       int32
}

// AuditEntry is an audit_entry row as stored, with the category's PII keys to mask (READ_USER_PII on the subject refused).
type AuditEntry struct {
	ID                                              uuid.UUID
	Category, Action                                string
	Initiator, EffectiveActor, Subject, Correlation *uuid.UUID
	InitiatorRole, Outcome                          *string
	Payload                                         json.RawMessage
	CreatedAt                                       time.Time
	MaskKeys                                        []string
}

type AuditPage struct {
	Entries []AuditEntry
	Total   int
	HasNext bool
	Headers BootDocument
}

type AuditGroup struct {
	Category               string
	Outcome, InitiatorRole *string
	Day                    time.Time
	Count                  int
}

type AuditSummary struct {
	Entries, UniqueSubjects int
	Groups                  []AuditGroup
}

type AuditReadService struct {
	Repo interface {
		PlatformFieldReader
		AuditEntriesPage(ctx context.Context, query AuditQuery) (allowed bool, total int, entries []AuditEntry, err error)
		AuditAggregate(context.Context, *string, time.Time) (bool, AuditSummary, error)
	}
	Reader SubtreeRepository
}

// AuditFaces is what an audit page faces: each role's ids (subject, initiator, effective actor) only when that role is selected.
type AuditFaces struct {
	Selection                             SpaceSelection
	Subjects, Initiators, EffectiveActors bool
}

// Entries is one page of audit entries under PLATFORM_AUDIT_READ, their payloads masked, with one face batch for the
// selected roles' ids.
func (s *AuditReadService) Entries(ctx context.Context, query AuditQuery, first int, after *string, faces AuditFaces) (*AuditPage, error) {
	limit, err := clampPage(&first, auditEntriesPageLimit)
	if err != nil {
		return nil, err
	}
	if query.AfterCreated, query.AfterID, err = keysetAfter(after); err != nil {
		return nil, err
	}
	return s.readPage(ctx, query, limit, faces)
}

// AuditHistoryLimit is analyze_audit_log's user_history maximum (S23-LIST-PAGE-500; the user, 2026-12-29).
const AuditHistoryLimit = 500

func (s *AuditReadService) History(ctx context.Context, query AuditQuery, limit int32) (*AuditPage, error) {
	return s.readPage(ctx, query, min(max(limit, 1), AuditHistoryLimit)+1, AuditFaces{})
}

func (s *AuditReadService) Summary(ctx context.Context, category *string, since time.Time) (AuditSummary, error) {
	allowed, summary, err := s.Repo.AuditAggregate(ctx, category, since)
	if err == nil && !allowed {
		err = domain.ErrForbidden
	}
	return summary, err
}

func (s *AuditReadService) readPage(ctx context.Context, query AuditQuery, limit int32, faces AuditFaces) (*AuditPage, error) {
	query.Limit = limit
	page := &AuditPage{Headers: BootDocument{}}
	err := s.Reader.WithReadScope(ctx, func(ctx context.Context) error {
		allowed, total, entries, err := s.Repo.AuditEntriesPage(ctx, query)
		switch {
		case err != nil:
			return err
		case !allowed:
			return domain.ErrForbidden
		}
		if page.HasNext = len(entries) == int(limit); page.HasNext {
			entries = entries[:limit-1]
		}
		page.Total, page.Entries = total, entries
		var ids, actors []uuid.UUID
		for i := range entries {
			if err := entries[i].mask(); err != nil {
				return err
			}
			if entries[i].Initiator != nil && faces.Initiators {
				actors = append(actors, *entries[i].Initiator)
			}
			if entries[i].EffectiveActor != nil && faces.EffectiveActors {
				actors = append(actors, *entries[i].EffectiveActor)
			}
			if entries[i].Subject != nil && faces.Subjects {
				ids = append(ids, *entries[i].Subject)
			}
		}
		page.Headers, err = faceBatch(ctx, s.Repo, s.Reader, ids, actors, faces.Selection)
		return err
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

// mask nulls each of the category's declared PII keys the caller may not read on the subject.
func (e *AuditEntry) mask() error {
	if len(e.MaskKeys) == 0 {
		return nil
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		return fmt.Errorf("audit entry %s payload: %w", e.ID, err)
	}
	for _, key := range e.MaskKeys {
		if _, ok := payload[key]; ok {
			payload[key] = json.RawMessage("null")
		}
	}
	masked, err := json.Marshal(payload)
	e.Payload = masked
	return err
}
