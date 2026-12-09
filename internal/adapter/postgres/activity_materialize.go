package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) MaterializeActivity(ctx context.Context, event app.OutboxMessage) (string, error) {
	outcome := "dependency_retry"
	err := s.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		var err error
		outcome, err = tx.(*transaction).materializeActivity(ctx, event)
		return err
	})
	if err != nil {
		return "dependency_retry", err
	}
	return outcome, err
}

func (t *transaction) materializeActivity(ctx context.Context, event app.OutboxMessage) (string, error) {
	source, err := retainedActivitySource(ctx, t.q, event)
	if err != nil {
		return "dependency_retry", err
	}
	if source.Kind != event.Kind || source.AggregateID != event.AggregateID || !source.CreatedAt.Equal(event.CreatedAt) {
		return "invalid", nil
	}
	return t.projectActivity(ctx, event.ID, source)
}

func (t *transaction) projectActivity(ctx context.Context, id int64, source sqlc.ActivitySourceRow) (string, error) {
	payload, err := t.q.RedactActivityPayload(ctx, source.Payload)
	if err != nil {
		return activityFailure(err)
	}
	seconds, err := parseActivityRetention(source.Retention)
	if err != nil {
		return "dependency_retry", err
	}
	row, err := t.q.MaterializeActivity(ctx, sqlc.MaterializeActivityParams{Kind: source.Kind, Payload: payload, OutboxID: id, MaxAgeSeconds: seconds, SourceCreatedAt: source.CreatedAt, Declaration: source.Declaration})
	if err != nil {
		return activityFailure(err)
	}
	t.SignalAfterCommit(app.LiveCreated, row.Spaces, &app.LiveCreation{Kind: "activity"}) // the feed is re-read, not the row
	return row.Outcome, nil
}

func retainedActivitySource(ctx context.Context, q *sqlc.Queries, event app.OutboxMessage) (sqlc.ActivitySourceRow, error) {
	source, err := q.ActivitySource(ctx, event.ID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return source, app.ErrOutboxSourceMissing
	case err != nil:
		return source, fmt.Errorf("%w: %w", app.ErrOutboxSourceRead, mapErr(err))
	case source.Redelivery > event.Redelivery:
		return source, app.ErrOutboxAttemptStale
	case source.Redelivery < event.Redelivery:
		return source, app.ErrOutboxAttemptFuture
	default:
		return source, nil
	}
}

func activityFailure(err error) (string, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return "dependency_retry", fmt.Errorf("retained activity source unavailable: %w", domain.ErrUnavailable)
	}
	return "dependency_retry", mapErr(err)
}
