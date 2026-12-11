package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/search"
)

const outboxPollInterval = time.Second
const outboxBatchTimeout = 5 * time.Second
const outboxStartupMaxBackoff = 30 * time.Second

type coreOutbox struct {
	bindings     []kind.Binding
	handlers     map[string]app.ConsumerHandler
	deadLetters  app.DeadLetterStore
	backoff      []time.Duration
	vcCompletion func(context.Context, app.VCCompletion) error
	search       *search.Service
	// poll is how often the relay looks for unpublished rows; zero means outboxPollInterval.
	poll time.Duration
}

// connectBroker connects the one NATS client the outbox relay, its consumers and the live subscriptions share; the caller
// closes it after serving.
func connectBroker(ctx context.Context, url string, logger *zap.Logger) (*natsadapter.Client, func(), error) {
	broker, err := retryBrokerStartup(ctx, "connect broker", logger, func(attempt context.Context) (*natsadapter.Client, error) {
		return natsadapter.Connect(attempt, url, logger)
	})
	if err != nil {
		return nil, nil, logging.Diagnostic("start NATS broker").Wrap(err)
	}
	return broker, func() {
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), outboxBatchTimeout)
		defer cancel()
		warnOnCloseError(logger, "outbox broker close failed", broker.Close(shutdown))
	}, nil
}

func serveWithOutbox(ctx context.Context, store app.RelayStore, outbox coreOutbox, broker *natsadapter.Client, logger *zap.Logger, serve func(context.Context) error) error {
	groups := map[string][]kind.Binding{}
	for _, binding := range outbox.bindings {
		if binding.Owner != "core" {
			continue
		}
		group := groups[binding.Capability]
		if len(group) > 0 && group[0].Handler != binding.Handler {
			return logging.Diagnostic("core outbox capability declares more than one handler").Annotate(fmt.Errorf("core capability %q declares more than one handler", binding.Capability))
		}
		groups[binding.Capability] = append(group, binding)
	}
	consumers := make(map[string]*natsadapter.Consumer, len(groups))
	for capability, bindings := range groups {
		consumer, err := retryBrokerStartup(ctx, "register consumer "+capability, logger, func(attempt context.Context) (*natsadapter.Consumer, error) {
			switch capability {
			case search.ProjectionCapability:
				return broker.Consumer(attempt, capability, bindings, nil, outbox.deadLetters, outbox.backoff,
					natsadapter.ConsumerOptions{Coalescing: &natsadapter.Coalescing{Keys: search.Keys, Reconcile: outbox.search.Reconcile, Window: 250 * time.Millisecond}})
			case search.ReindexCapability:
				// A full pass has to finish its database and index pages before the broker redelivers.
				return broker.Consumer(attempt, capability, bindings, outbox.handlers[bindings[0].Handler], outbox.deadLetters,
					outbox.backoff, natsadapter.ConsumerOptions{AckWait: 30 * time.Minute})
			default:
				return broker.Consumer(attempt, capability, bindings, outbox.handlers[bindings[0].Handler], outbox.deadLetters, outbox.backoff)
			}
		})
		if err != nil {
			return logging.Diagnostic("start outbox consumer").Annotate(fmt.Errorf("outbox capability %q: %w", capability, err))
		}
		consumers[capability] = consumer
	}
	running, stop := context.WithCancel(ctx)
	defer stop()
	group, running := errgroup.WithContext(running)
	if outbox.vcCompletion != nil {
		consumer, err := retryBrokerStartup(ctx, "register VC completion consumer", logger, broker.VCCompletionConsumer)
		if err != nil {
			return logging.Diagnostic("start VC completion consumer").Wrap(err)
		}
		group.Go(func() error {
			return outboxRunError(running, broker.RunVCCompletions(running, consumer, outbox.vcCompletion))
		})
	}
	for capability, consumer := range consumers {
		group.Go(func() error {
			if err := outboxRunError(running, consumer.Run(running)); err != nil {
				return logging.Diagnostic("run outbox consumer").Annotate(fmt.Errorf("outbox capability %q: %w", capability, err))
			}
			return nil
		})
	}
	group.Go(func() error {
		runOutboxRelay(running, &app.RelayService{Store: store, Publisher: broker}, cmp.Or(outbox.poll, outboxPollInterval), logger)
		return nil
	})
	serveErr := serve(running)
	stop()
	if err := group.Wait(); err != nil {
		return err
	}
	return serveErr
}

func outboxRunError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// A retry creates or updates the same stream or durable if a reconnect lost the response.
func retryBrokerStartup[T any](ctx context.Context, operation string, logger *zap.Logger, run func(context.Context) (T, error)) (T, error) {
	var zero T
	for delay := time.Second; ctx.Err() == nil; delay = min(delay*2, outboxStartupMaxBackoff) {
		attempt, cancel := context.WithTimeout(ctx, outboxBatchTimeout)
		result, err := run(attempt)
		cancel()
		if err == nil {
			return result, nil
		}
		if ctx.Err() != nil {
			break
		}
		var transient error
		for _, cause := range [...]error{
			natsgo.ErrNoServers, natsgo.ErrDisconnected, natsgo.ErrConnectionReconnecting,
			natsgo.ErrNoResponders, natsgo.ErrTimeout, context.DeadlineExceeded, io.EOF,
		} {
			if errors.Is(err, cause) {
				transient = cause
				break
			}
		}
		if transient == nil {
			if _, dns := errors.AsType[*net.DNSError](err); dns {
				transient = logging.Diagnostic("NATS host lookup failed")
			} else if network, ok := errors.AsType[net.Error](err); ok && network.Timeout() {
				transient = logging.Diagnostic("NATS network timeout")
			} else {
				return zero, err
			}
		}
		logger.Warn("NATS startup failed, retrying", zap.String("operation", operation), zap.Duration("retryIn", delay),
			logging.ErrorDetails(logging.Diagnostic(transient.Error()).Annotate(err)))
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
	return zero, ctx.Err()
}

func runOutboxRelay(ctx context.Context, relay *app.RelayService, poll time.Duration, logger *zap.Logger) {
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for ctx.Err() == nil {
		batch, cancel := context.WithTimeout(ctx, outboxBatchTimeout)
		_, err := relay.Run(batch)
		cancel()
		if err != nil && ctx.Err() == nil {
			logger.Warn("outbox relay batch failed", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
