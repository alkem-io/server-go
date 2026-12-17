package nats

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

// resumePoint tracks the oldest pending redelivery or the next stream sequence.
type resumePoint struct {
	next     uint64
	retrying map[uint64]struct{}
}

func (r *resumePoint) seen(seq uint64, retry bool) {
	r.next = max(r.next, seq+1)
	if retry {
		r.retrying[seq] = struct{}{}
	} else {
		delete(r.retrying, seq)
	}
}

func (r *resumePoint) from() uint64 {
	from := r.next
	for seq := range r.retrying {
		from = min(from, seq)
	}
	return from
}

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
	resume := &resumePoint{next: next, retrying: map[uint64]struct{}{}}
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
				messages, _, err = c.kindMessages(ctx, kind, durable, resume.from())
				continue
			}
			msg, nextErr := messages.Next(jetstream.NextContext(ctx))
			if nextErr != nil {
				messages.Stop()
				err = nextErr
				continue
			}
			retry := c.deliver(ctx, kind, msg, handle)
			if meta, metaErr := msg.Metadata(); durable == "" && metaErr == nil {
				resume.seen(meta.Sequence.Stream, retry)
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

// deliver settles one message and reports whether it was handed back for a redelivery.
func (c *Client) deliver(ctx context.Context, kind string, msg jetstream.Msg, handle func(context.Context, Envelope) error) bool {
	var event Envelope
	if err := json.Unmarshal(msg.Data(), &event); err != nil {
		_ = msg.Term()
		return false
	}
	trace := logging.ParseCorrelation(msg.Headers().Values(logging.CorrelationHeader))
	delivery := app.WithRequestLogger(context.WithValue(ctx, logging.CorrelationKey{}, trace), c.logger)
	attempt, cancel := context.WithTimeout(delivery, 5*time.Second)
	defer cancel()
	if err := handle(attempt, event); err != nil {
		logging.Logger(delivery).Warn("handle "+kind, zap.Stringer("entityId", event.AggregateID), zap.Error(err))
		_ = msg.NakWithDelay(time.Second)
		return true
	}
	return msg.Ack() != nil
}

const AccessChangedKind = "access.changed.v1"

func (e Envelope) AccessScope() (app.AccessScope, error) {
	var scope app.AccessScope
	err := json.Unmarshal(e.Payload, &scope)
	scope.ID = e.AggregateID
	if err != nil || !scope.Valid() {
		return app.AccessScope{}, fmt.Errorf("invalid access change scope")
	}
	return scope, nil
}
