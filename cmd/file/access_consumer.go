package main

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/logging"
)

const accessConsumerMaxBackoff = 30 * time.Second

// serveAccessChanges rechecks stored Office tokens on each access change. The broker is not needed to serve files, so the
// consumer registers in the background and retries with backoff until the broker answers; access changes it missed wait
// in the stream for it. It returns once ctx ends and the consumer is closed.
func serveAccessChanges(ctx context.Context, url string, logger *zap.Logger, recheck func(context.Context, domain.AccessScope) error) {
	for backoff := time.Second; ctx.Err() == nil; backoff = min(2*backoff, accessConsumerMaxBackoff) {
		broker, err := nats.Connect(ctx, url, logger)
		if err != nil {
			err = logging.Diagnostic("NATS connection").Wrap(err)
		} else {
			var stop func()
			stop, err = broker.ConsumeKind(ctx, nats.AccessChangedKind, "wopi-access-change", func(ctx context.Context, event nats.Envelope) error {
				scope, err := event.AccessScope()
				if err != nil {
					return err
				}
				return recheck(ctx, scope)
			})
			if err != nil {
				err = logging.Diagnostic("WOPI access change consumer").Wrap(err)
			} else {
				// The consumer starts at the facts published after it was created; one recheck of every stored token
				// covers those issued before. A failed recheck, such as Core not being up yet, closes the consumer and
				// retries below, so the tokens issued before it existed are not left unchecked.
				if err = recheck(ctx, domain.AccessScope{Kind: "subtree", ID: entity.PlatformID}); err == nil {
					<-ctx.Done()
				} else {
					err = logging.Diagnostic("WOPI token recheck").Wrap(err)
				}
				stop()
			}
			shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if closeErr := broker.Close(shutdown); closeErr != nil {
				logger.Warn("close NATS", zap.Error(closeErr))
			}
			cancel()
			if err == nil || ctx.Err() != nil {
				return
			}
		}
		logger.Warn("WOPI access change consumer unavailable, retrying", logging.ErrorDetails(err), zap.Duration("in", backoff))
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
	}
}
