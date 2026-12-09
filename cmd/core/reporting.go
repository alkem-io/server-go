package main

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/reporting"
)

func contributionReporting(store *postgres.Store, cfg *config.Reporting, actor uuid.UUID) (*reporting.Handler, error) {
	return reporting.New(cfg, func(ctx context.Context, event app.OutboxMessage) ([]byte, error) {
		bound := app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
		return store.ReportingPayload(bound, event)
	})
}
