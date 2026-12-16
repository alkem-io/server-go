package nats

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

func (c *Client) kindMessages(ctx context.Context, kind string) (jetstream.MessagesContext, error) {
	consumer, err := c.js.CreateConsumer(ctx, StreamName, jetstream.ConsumerConfig{
		FilterSubject: subjectPrefix + kind + ".*",
		DeliverPolicy: jetstream.DeliverNewPolicy,
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	if err != nil {
		return nil, err
	}
	return consumer.Messages()
}

// ConsumeKind hands each fact of one outbox kind published from now on to handle, by its aggregate id, until stopped.
func (c *Client) ConsumeKind(ctx context.Context, kind string, handle func(context.Context, uuid.UUID) error) (func(), error) {
	messages, err := c.kindMessages(ctx, kind)
	if err != nil {
		return nil, err
	}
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
				messages, err = c.kindMessages(ctx, kind)
				continue
			}
			msg, nextErr := messages.Next(jetstream.NextContext(ctx))
			if nextErr != nil {
				messages.Stop()
				err = nextErr
				continue
			}
			var event Envelope
			if err := json.Unmarshal(msg.Data(), &event); err != nil {
				_ = msg.Term()
				continue
			}
			trace := logging.ParseCorrelation(msg.Headers().Values(logging.CorrelationHeader))
			delivery := app.WithRequestLogger(context.WithValue(ctx, logging.CorrelationKey{}, trace), c.logger)
			attempt, cancel := context.WithTimeout(delivery, 5*time.Second)
			handleErr := handle(attempt, event.AggregateID)
			cancel()
			if handleErr != nil {
				logging.Logger(delivery).Warn("handle "+kind, zap.Stringer("entityId", event.AggregateID), zap.Error(handleErr))
				_ = msg.NakWithDelay(time.Second)
				continue
			}
			_ = msg.Ack()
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
