package main

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func followPlatformConfiguration(ctx context.Context, broker *nats.Client, snapshot *app.PublicConfig, logger *zap.Logger) error {
	facts, reconnects, err := broker.ConfigurationChanges(ctx, app.PlatformSettingsChanged, entity.PlatformID)
	if err != nil {
		return err
	}
	// Subscribe before rereading, so a commit during startup also reaches this instance.
	if err := snapshot.Refresh(ctx); err != nil {
		return err
	}
	go func() {
		var retry <-chan time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-facts:
			case _, open := <-reconnects:
				if !open {
					return
				}
			case <-retry:
			}
			retry = nil
			if err := snapshot.Refresh(ctx); err != nil {
				logger.Warn("refresh platform configuration", zap.Error(err))
				retry = time.After(time.Second)
			}
		}
	}()
	return nil
}
