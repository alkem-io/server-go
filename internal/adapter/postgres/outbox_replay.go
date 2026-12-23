package postgres

import (
	"context"
	"fmt"
	"math"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/domain"
)

func deadLetterID(capability string, id int64, attempt int16) uuid.UUID {
	name := fmt.Sprintf("alkemio/outbox/dead-letter/v1/%s/%d/%d", capability, id, attempt)
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(name))
}

func (t *transaction) ReplayOutbox(ctx context.Context, ids []int64, capability string) error {
	rows, err := t.q.ReadOutboxReplayBatch(ctx, ids)
	if err != nil {
		return mapErr(err)
	}
	if len(rows) != len(ids) {
		return domain.ErrNotFound
	}
	var replay sqlc.ReplayOutboxBatchParams
	for _, row := range rows {
		if !t.registry.outboxReplay[row.Kind][capability] {
			return fmt.Errorf("outbox binding is not qualified for replay: %w", domain.ErrForbidden)
		}
		if retention := t.registry.outboxRetention[row.Kind]; retention.maxAge > 0 && !retention.retryUnpublished &&
			row.CheckedAt.Sub(row.CreatedAt) >= retention.maxAge {
			return fmt.Errorf("outbox source crossed its publication deadline: %w", domain.ErrConflict)
		}
		if row.PublishedAt == nil || row.Redelivery == math.MaxInt16 {
			return fmt.Errorf("outbox attempt is active or exhausted: %w", domain.ErrConflict)
		}
		replay.Ids = append(replay.Ids, row.ID)
		replay.Attempts = append(replay.Attempts, row.Redelivery)
		replay.Letters = append(replay.Letters, deadLetterID(capability, row.ID, row.Redelivery))
	}
	updated, err := t.q.ReplayOutboxBatch(ctx, replay)
	if err == nil && updated != int64(len(rows)) {
		return fmt.Errorf("current outbox attempt has no matching dead letter: %w", domain.ErrConflict)
	}
	return mapErr(err)
}
