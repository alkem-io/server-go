package app

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

const ActivityHandlerName = "activity.materialize"

type ActivityRepository interface {
	MaterializeActivity(context.Context, OutboxMessage) (string, error)
}

type ActivityConsumer struct {
	repository ActivityRepository
	actor      uuid.UUID
	logger     *zap.Logger
}

func NewActivityConsumer(repository ActivityRepository, coreActor uuid.UUID, logger *zap.Logger) *ActivityConsumer {
	return &ActivityConsumer{repository: repository, actor: coreActor, logger: logger}
}

func (*ActivityConsumer) ChecksRetainedSource() {}

func (c *ActivityConsumer) Handle(ctx context.Context, event OutboxMessage) error {
	ctx = WithActor(ctx, ActorContext{Requester: c.actor, Effective: c.actor})
	ctx = WithRequestLogger(ctx, c.logger.Named("activity"))
	logger := RequestLogger(ctx)
	outcome, err := c.repository.MaterializeActivity(ctx, event)
	fields := []zap.Field{zap.Int64("outboxID", event.ID), zap.String("kind", event.Kind), zap.Stringer("entityId", event.AggregateID)}
	if errors.Is(err, ErrOutboxSourceMissing) {
		logger.Warn("activity delivery skipped", append(fields, zap.String("outcome", "source_missing"))...)
		return nil
	}
	fields = append(fields, zap.String("outcome", outcome))
	if err != nil {
		logger.Warn("activity delivery failed", append(fields, zap.Error(err))...)
		return err
	}
	logger.Info("activity delivery completed", fields...)
	return nil
}
