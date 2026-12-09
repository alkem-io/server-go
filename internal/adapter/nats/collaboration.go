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

func (c *Client) documentDeletionMessages(ctx context.Context) (jetstream.MessagesContext, error) {
	consumer, err := c.js.CreateConsumer(ctx, StreamName, jetstream.ConsumerConfig{
		FilterSubject: subjectPrefix + "document.deleted.v1.*",
		DeliverPolicy: jetstream.DeliverNewPolicy,
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	if err != nil {
		return nil, err
	}
	return consumer.Messages()
}

func (c *Client) ConsumeDocumentDeletions(ctx context.Context, closeRoom func(context.Context, uuid.UUID) error) (func(), error) {
	messages, err := c.documentDeletionMessages(ctx)
	if err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func(ctx context.Context) {
		defer close(done)
		for ctx.Err() == nil {
			if err != nil {
				c.logger.Error("document deletion subscription failed", zap.Error(err))
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
				messages, err = c.documentDeletionMessages(ctx)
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
			closeErr := closeRoom(attempt, event.AggregateID)
			cancel()
			if closeErr != nil {
				logging.Logger(delivery).Warn("close deleted collaboration document", zap.Stringer("entityId", event.AggregateID), zap.Error(closeErr))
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
