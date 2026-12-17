package main

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
)

func startWOPIAccess(ctx context.Context, url string, store *postgres.Store, core *httpadapter.FileCoreClient, logger *zap.Logger) (func(), error) {
	startup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	broker, err := nats.Connect(startup, url, logger)
	if err != nil {
		return nil, err
	}
	closeBroker := func() {
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := broker.Close(shutdown); err != nil {
			logger.Warn("close WOPI broker", zap.Error(err))
		}
	}
	// The platform-wide startup fact also checks the tokens that predate this consumer.
	stop, err := broker.ConsumeKind(ctx, nats.AccessChangedKind, "wopi-access-change", func(ctx context.Context, event nats.Envelope) error {
		scope, err := event.AccessScope()
		if err != nil {
			return err
		}
		return store.RecheckWOPITokens(ctx, scope, core.LiveAccess)
	})
	if err != nil {
		closeBroker()
		return nil, fmt.Errorf("WOPI access change consumer: %w", err)
	}
	return func() {
		stop()
		closeBroker()
	}, nil
}
