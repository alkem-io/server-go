package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

func withNotificationRuntime(ctx context.Context, store *postgres.Store, delivery *app.NotificationDeliveryWorker, interval time.Duration, logger *zap.Logger, serve func(context.Context) error) error {
	if err := store.EnsureNotificationPartitions(ctx); err != nil {
		return logging.Diagnostic("prepare notification partitions").Wrap(err)
	}
	ctx, cancel := context.WithCancel(ctx)
	ctx = app.WithRequestLogger(ctx, logger)
	logFailure := func(cause any, panicked bool) {
		logger.Warn("notification job failed", zap.Any("cause", cause), zap.Bool("panic", panicked))
	}
	var workers sync.WaitGroup
	workers.Go(func() {
		app.TickLoop(ctx, interval, 0, func(ctx context.Context) error {
			return errors.Join(store.EnsureNotificationPartitions(ctx), store.SweepNotifications(ctx), store.SweepExpiredPublishedOutbox(ctx))
		}, logFailure)
	})
	if delivery != nil {
		workers.Go(func() { app.TickLoop(ctx, outboxPollInterval, 0, delivery.Drain, logFailure) })
	}
	defer func() { cancel(); workers.Wait() }()
	return serve(ctx)
}
