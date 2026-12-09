package app

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

const NotificationCapability = "notifications"
const NotificationHandlerName = "notifications.intake"

type NotificationConsumer struct {
	Apply  func(context.Context, int64, string) (bool, error)
	Actor  uuid.UUID
	Logger *zap.Logger
	Origin string
}

func (c *NotificationConsumer) Handle(ctx context.Context, event OutboxMessage) error {
	ctx = WithActor(ctx, ActorContext{Requester: c.Actor, Effective: c.Actor})
	ctx = WithRequestLogger(ctx, c.Logger.Named("notifications"))
	logger := RequestLogger(ctx)
	expired, err := c.Apply(ctx, event.ID, strings.TrimRight(c.Origin, "/"))
	if err != nil {
		logger.Warn("notification intake failed", zap.Int64("outboxID", event.ID), zap.String("kind", event.Kind), zap.Error(err))
	} else if expired {
		logger.Info("notification intake expired", zap.Int64("outboxID", event.ID),
			zap.String("kind", event.Kind), zap.String("outcome", "activation_age_exceeded"))
	}
	return err
}
