package main

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

const accessConsumerMaxBackoff = 30 * time.Second

// serveAccessChanges rechecks stored Office tokens on each access change. The broker is not needed to serve files, so the
// consumer registers in the background and retries with backoff until the broker answers; access changes it missed wait
// in the stream for it. It returns once ctx ends and the consumer is closed.
func serveAccessChanges(ctx context.Context, url string, logger *zap.Logger, recheck func(context.Context, domain.AccessScope) error) {
	for backoff := time.Second; ctx.Err() == nil; backoff = min(2*backoff, accessConsumerMaxBackoff) {
		broker, err := nats.Connect(ctx, url, logger)
		if err == nil {
			var stop func()
			stop, err = broker.ConsumeKind(ctx, nats.AccessChangedKind, "wopi-access-change", func(ctx context.Context, event nats.Envelope) error {
				scope, err := event.AccessScope()
				if err != nil {
					return err
				}
				return recheck(ctx, scope)
			})
			if err == nil {
				// The consumer starts at the facts published after it was created; one recheck of every stored token
				// covers those issued before. A failure is logged and does not stop File.
				if failed := recheck(ctx, domain.AccessScope{Kind: "subtree", ID: entity.PlatformID}); failed != nil && ctx.Err() == nil {
					logger.Error("WOPI token recheck at start failed", zap.Error(failed))
				}
				<-ctx.Done()
				stop()
			}
			_ = broker.Close(context.WithoutCancel(ctx))
			if err == nil {
				return
			}
		}
		logger.Warn("WOPI access change consumer unavailable, retrying", zap.Error(err), zap.Duration("in", backoff))
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
	}
}
