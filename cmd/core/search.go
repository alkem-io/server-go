package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	searchadapter "github.com/alkem-io/server-go/internal/adapter/search"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/devtoken"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/search"
	"github.com/alkem-io/server-go/internal/secretbox"
)

// searchServices builds the search root's service and, when search is on, its background indexing over the same index
// adapter. With search off the root answers unavailable after validating, and nothing indexes.
func searchServices(ctx context.Context, store *postgres.Store, cfg *config.Config, logger *zap.Logger) (*app.SearchService, *search.Service, error) {
	declarations, err := store.SearchDeclarations(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("search declarations: %w", err)
	}
	query := &app.SearchService{Reads: store, Declarations: declarations}
	if cfg.Search == nil {
		logger.Info("search is off")
		return query, nil, nil
	}
	if cfg.DocumentOpen.CollabEditURL == "" || cfg.DocumentOpen.FileInternalURL == "" {
		return nil, nil, fmt.Errorf("search requires COLLAB_EDIT_URL and FILE_INTERNAL_URL")
	}
	index, err := searchadapter.New(searchadapter.Config{URL: cfg.Search.URL, APIKey: cfg.Search.APIKey, Prefix: "phoenix", CACert: cfg.Search.CACert})
	if err != nil {
		return nil, nil, err
	}
	mac := hmac.New(sha256.New, devtoken.DecodeKey(cfg.Identity.Session.SigningKey))
	_, _ = mac.Write([]byte("alkemio/search/continuation/v1"))
	key, err := secretbox.NewKey(app.MCPCursorKeyVersion, mac.Sum(nil))
	if err != nil {
		return nil, nil, err
	}
	query.Index, query.CursorKey = index, key
	return query, search.New(search.Deps{Index: index, Store: store, Declarations: declarations,
		QueueBackfill: func(ctx context.Context) error { return enqueueSearchReindex(ctx, store) },
		DocumentText:  search.DocumentTextReader(cfg.DocumentOpen.CollabEditURL, cfg.DocumentOpen.FileInternalURL, logger)}), nil
}

func enqueueSearchReindex(ctx context.Context, store app.Transactor) error {
	return store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		return tx.Enqueue(ctx, []kind.OutboxEvent{app.SearchReindexCommand(nil)})
	})
}

// Search maintenance uses the common worker loop. The full pass always runs as an outbox command.
func runSearchMaintenance(ctx context.Context, store app.Transactor, worker *search.Service, logger *zap.Logger) {
	if worker == nil {
		return
	}
	var next time.Time
	app.TickLoop(ctx, time.Minute, 30*time.Second, func(ctx context.Context) error {
		now := time.Now().UTC()
		if next.IsZero() {
			if err := worker.Prepare(ctx); err != nil {
				return err
			}
			next = now.Truncate(24 * time.Hour).Add(2 * time.Hour)
			if !now.Before(next) {
				next = next.Add(24 * time.Hour)
			}
		}
		if now.Before(next) {
			return nil
		}
		if err := enqueueSearchReindex(ctx, store); err != nil {
			return err
		}
		next = next.Add(24 * time.Hour)
		return nil
	}, func(cause any, panicked bool) {
		detail := zap.Any("cause", cause)
		if err, ok := cause.(error); ok {
			detail = logging.ErrorDetails(err)
		}
		logger.Error("search maintenance failed", detail, zap.Bool("panic", panicked))
	})
}
