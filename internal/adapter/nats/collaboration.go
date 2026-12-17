package nats

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

func (c *Client) kindMessages(ctx context.Context, kind, durable string, from uint64) (jetstream.MessagesContext, uint64, error) {
	cfg := jetstream.ConsumerConfig{FilterSubject: subjectPrefix + kind + ".*", AckPolicy: jetstream.AckExplicitPolicy}
	var consumer jetstream.Consumer
	var err error
	switch {
	case durable != "":
		cfg.Durable, cfg.DeliverPolicy = durable, jetstream.DeliverAllPolicy
		consumer, err = c.js.CreateOrUpdateConsumer(ctx, StreamName, cfg)
	case from == 0:
		cfg.DeliverPolicy = jetstream.DeliverNewPolicy
		consumer, err = c.js.CreateConsumer(ctx, StreamName, cfg)
	default:
		cfg.DeliverPolicy, cfg.OptStartSeq = jetstream.DeliverByStartSequencePolicy, from
		consumer, err = c.js.CreateConsumer(ctx, StreamName, cfg)
	}
	if err != nil {
		return nil, from, err
	}
	messages, err := consumer.Messages()
	return messages, consumer.CachedInfo().Delivered.Stream + 1, err
}

// ConsumeKind hands each fact to handle and acknowledges it after handle succeeds.
// An ephemeral consumer starts with new facts and resumes from its last position.
func (c *Client) ConsumeKind(ctx context.Context, kind, durable string, handle func(context.Context, Envelope) error) (func(), error) {
	messages, next, err := c.kindMessages(ctx, kind, durable, 0)
	if err != nil {
		return nil, err
	}
	retrying := map[uint64]struct{}{}
	ctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func(ctx context.Context) {
		defer close(done)
		for ctx.Err() == nil {
			if err != nil {
				c.logger.Error(kind+" subscription failed", zap.Error(err))
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
				from := next
				for seq := range retrying {
					from = min(from, seq)
				}
				messages, _, err = c.kindMessages(ctx, kind, durable, from)
				continue
			}
			msg, nextErr := messages.Next(jetstream.NextContext(ctx))
			if nextErr != nil {
				messages.Stop()
				err = nextErr
				continue
			}
			var event Envelope
			var retry bool
			if err := json.Unmarshal(msg.Data(), &event); err != nil {
				_ = msg.Term()
			} else {
				trace := logging.ParseCorrelation(msg.Headers().Values(logging.CorrelationHeader))
				delivery := app.WithRequestLogger(context.WithValue(ctx, logging.CorrelationKey{}, trace), c.logger)
				var handleErr error
				if kind == "document.deleted.v1" {
					attempt, cancel := context.WithTimeout(delivery, 5*time.Second)
					handleErr = handle(attempt, event)
					cancel()
				} else {
					handleErr = handle(delivery, event)
				}
				if handleErr != nil {
					logging.Logger(delivery).Warn("handle "+kind, zap.Stringer("entityId", event.AggregateID), zap.Error(handleErr))
					_ = msg.NakWithDelay(time.Second)
					retry = true
				} else {
					retry = msg.Ack() != nil
				}
			}
			if meta, metaErr := msg.Metadata(); durable == "" && metaErr == nil {
				seq := meta.Sequence.Stream
				next = max(next, seq+1)
				if retry {
					retrying[seq] = struct{}{}
				} else {
					delete(retrying, seq)
				}
			}
		}
		if err == nil {
			messages.Stop()
		}
	}(ctx)
	return func() {
		stop()
		<-done
	}, nil
}

const AccessChangedKind = "access.changed.v1"

func (e Envelope) AccessScope() (domain.AccessScope, error) {
	var scope domain.AccessScope
	err := json.Unmarshal(e.Payload, &scope)
	scope.ID = e.AggregateID
	if err != nil || !scope.Valid() {
		return domain.AccessScope{}, fmt.Errorf("invalid access change scope")
	}
	return scope, nil
}
