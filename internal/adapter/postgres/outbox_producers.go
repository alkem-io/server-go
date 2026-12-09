package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/kind"
)

func (t *transaction) ProducerEvents(ctx context.Context, intent string, subject uuid.UUID) ([]kind.OutboxEvent, error) {
	rows, err := t.q.ActivityProducerRoutes(ctx, sqlc.ActivityProducerRoutesParams{Intent: intent, Subject: subject})
	if err != nil {
		return nil, fmt.Errorf("outbox producer routes: %w", mapErr(err))
	}
	events := make([]kind.OutboxEvent, len(rows))
	for i, row := range rows {
		events[i] = kind.OutboxEvent{Kind: row.Kind, AggregateID: row.AggregateID, Payload: row.Payload}
	}
	return events, nil
}
