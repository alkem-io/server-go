package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

type abandonedOutboxAudit struct {
	OutboxID   int64       `json:"outbox_id"`
	Redelivery int16       `json:"redelivery"`
	Kind       string      `json:"kind"`
	SubjectIDs []uuid.UUID `json:"subject_ids"`
	AgeSeconds int64       `json:"age_seconds"`
}

func (s *Store) PublishBatch(ctx context.Context, limit int32, publish func(context.Context, app.OutboxMessage) error) (int, error) {
	queries := unboundQueries(s.source)
	rows, err := queries.PendingOutbox(ctx, limit)
	if err != nil {
		return 0, fmt.Errorf("read pending outbox: %w", err)
	}
	marked := 0
	for _, row := range rows {
		// An unpublished row is abandoned one lifetime after creation, and a published message expires then too, so no
		// copy outlives its row. A kind that never expires has no lifetime: it retries, and its message waits for its
		// consumer.
		lifetime := s.registry.outboxRetention[row.Kind].maxAge
		if age := time.Since(row.CreatedAt); lifetime > 0 && age >= lifetime {
			if err := s.abandonOutbox(ctx, row, age); err != nil {
				return marked, err
			}
			continue
		}
		message := app.OutboxMessage{ID: row.ID, Redelivery: row.Redelivery, Kind: row.Kind,
			AggregateID: row.AggregateID, Payload: row.Payload, CreatedAt: row.CreatedAt, CorrelationID: row.CorrelationID}
		if row.TraceParent != nil {
			message.TraceParent = *row.TraceParent
		}
		if lifetime > 0 {
			message.ExpiresAt = row.CreatedAt.Add(lifetime)
		}
		if err := publish(ctx, message); err != nil {
			return marked, fmt.Errorf("publish outbox %d: %w", row.ID, err)
		}
		n, err := queries.MarkOutboxPublished(ctx, sqlc.MarkOutboxPublishedParams{ID: row.ID, Redelivery: row.Redelivery})
		if err != nil {
			return marked, fmt.Errorf("mark outbox %d published: %w", row.ID, err)
		}
		marked += int(n)
	}
	return marked, nil
}

func (s *Store) abandonOutbox(ctx context.Context, row sqlc.PendingOutboxRow, age time.Duration) error {
	auditID, body := encodeAbandonedOutbox(row, age)
	actor := app.ActorFrom(ctx)
	return mapErr(s.source.PlatformWrite(ctx, s.transactionBound, func(ctx context.Context, view *pgscope.View) error {
		_, err := s.BindView(view).q.AbandonOutbox(ctx, sqlc.AbandonOutboxParams{
			AuditID:    auditID,
			Payload:    body,
			OutboxID:   row.ID,
			Redelivery: row.Redelivery, InitiatorID: actor.Requester, EffectiveActorID: actor.Effective,
		})
		return err
	}))
}

func (s *Store) SweepExpiredPublishedOutbox(ctx context.Context) error {
	var policy sqlc.ExpirePublishedOutboxParams
	for kind, retention := range s.registry.outboxRetention {
		policy.Kinds = append(policy.Kinds, kind)
		policy.AgeSeconds = append(policy.AgeSeconds, int64(retention.maxAge/time.Second))
		policy.NotificationIntake = append(policy.NotificationIntake, retention.notificationIntake)
	}
	if len(policy.Kinds) == 0 {
		return nil
	}
	actor := app.ActorFrom(ctx)
	return mapErr(s.source.PlatformWrite(ctx, s.transactionBound, func(ctx context.Context, view *pgscope.View) error {
		q := s.BindView(view).q
		expired, err := q.ExpirePublishedOutbox(ctx, policy)
		if err != nil {
			return err
		}
		for _, row := range expired {
			auditID, body := encodeAbandonedOutbox(sqlc.PendingOutboxRow(row), time.Since(row.CreatedAt))
			if err := q.InsertOutboxAbandonment(ctx, sqlc.InsertOutboxAbandonmentParams{
				ID: auditID, SubjectID: row.AggregateID, Payload: body,
				InitiatorID: actor.Requester, EffectiveActorID: actor.Effective,
			}); err != nil {
				return err
			}
		}
		return q.DeleteFinishedAIInvocations(ctx, sqlc.DeleteFinishedAIInvocationsParams{
			AgeSeconds: s.registry.deliveryAge.Seconds(), BatchSize: 1000})
	}))
}

func encodeAbandonedOutbox(row sqlc.PendingOutboxRow, age time.Duration) (uuid.UUID, []byte) {
	body, _ := json.Marshal(abandonedOutboxAudit{
		OutboxID:   row.ID,
		Redelivery: row.Redelivery,
		Kind:       row.Kind,
		SubjectIDs: outboxSubjectIDs(row.Payload, row.AggregateID),
		AgeSeconds: int64(age / time.Second),
	})
	return uuid.NewSHA1(uuid.NameSpaceURL, fmt.Appendf(nil, "alkemio/outbox/abandoned/v1/%d/%d", row.ID, row.Redelivery)), body
}

func outboxSubjectIDs(payload []byte, aggregateID uuid.UUID) []uuid.UUID {
	var envelope struct {
		Refs struct {
			Subjects []uuid.UUID `json:"subjects"`
		} `json:"refs"`
	}
	if err := json.Unmarshal(payload, &envelope); err == nil && len(envelope.Refs.Subjects) > 0 {
		return envelope.Refs.Subjects
	}
	return []uuid.UUID{aggregateID}
}

func (s *Store) CurrentOutboxAttempts(ctx context.Context, ids []int64) (map[int64]int16, error) {
	rows, err := unboundQueries(s.source).CurrentOutboxAttempts(ctx, ids)
	if err != nil {
		return nil, mapErr(err)
	}
	attempts := make(map[int64]int16, len(rows))
	for _, row := range rows {
		attempts[row.ID] = row.Redelivery
	}
	return attempts, nil
}

func (s *Store) DeadLetter(ctx context.Context, letter app.DeadLetter) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		id := deadLetterID(letter.Capability, letter.Message.ID, letter.Message.Redelivery)
		var subject *uuid.UUID
		payload := map[string]any{"capability": letter.Capability, "subject": letter.Subject, "error": letter.Error}
		if letter.Message.ID <= 0 {
			name := fmt.Sprintf("alkemio/outbox/invalid/v1/%s/%d/%s", letter.Stream, letter.Sequence, letter.Capability)
			id = uuid.NewSHA1(uuid.NameSpaceURL, []byte(name))
			payload["stream"] = letter.Stream
			payload["sequence"] = strconv.FormatUint(letter.Sequence, 10)
		} else {
			subject = &letter.Message.AggregateID
			payload["outbox_id"] = strconv.FormatInt(letter.Message.ID, 10)
			payload["redelivery"] = letter.Message.Redelivery
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("encode dead letter: %w", err)
		}
		actor := app.ActorFrom(ctx)
		return mapErr(bound.q.InsertDeadLetter(ctx, sqlc.InsertDeadLetterParams{
			ID: id, SubjectID: subject, Payload: body,
			InitiatorID: actor.Requester, EffectiveActorID: actor.Effective,
		}))
	})
}
