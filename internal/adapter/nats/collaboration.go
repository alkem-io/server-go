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

// resumePoint is the stream sequence a recreated consumer starts from: the oldest fact still waiting for a
// redelivery, otherwise the one after the newest fact seen. The server deletes an ephemeral consumer after 5 s
// without pulls (a NATS disconnect, say); starting its successor at the stream's end would skip every fact stored
// in between, so a revoked guest would keep its session until it reconnected.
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

func (c *Client) kindMessages(ctx context.Context, kind string, from uint64) (jetstream.MessagesContext, error) {
	consumer, err := c.js.CreateConsumer(ctx, StreamName, jetstream.ConsumerConfig{
		FilterSubject: subjectPrefix + kind + ".*",
		DeliverPolicy: jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:   from,
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	if err != nil {
		return nil, err
	}
	return consumer.Messages()
}

// ConsumeKind hands each fact of one outbox kind published from now on to handle, by its aggregate id, until stopped.
// When the server deletes the consumer, its successor resumes at resumePoint, so no fact is skipped.
func (c *Client) ConsumeKind(ctx context.Context, kind string, handle func(context.Context, uuid.UUID) error) (func(), error) {
	stream, err := c.js.Stream(ctx, StreamName)
	if err != nil {
		return nil, err
	}
	resume := &resumePoint{next: stream.CachedInfo().State.LastSeq + 1, retrying: map[uint64]struct{}{}}
	messages, err := c.kindMessages(ctx, kind, resume.from())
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
				messages, err = c.kindMessages(ctx, kind, resume.from())
				continue
			}
			msg, nextErr := messages.Next(jetstream.NextContext(ctx))
			if nextErr != nil {
				messages.Stop()
				err = nextErr
				continue
			}
			retry := c.deliver(ctx, kind, msg, handle)
			if meta, metaErr := msg.Metadata(); metaErr == nil {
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
func (c *Client) deliver(ctx context.Context, kind string, msg jetstream.Msg, handle func(context.Context, uuid.UUID) error) bool {
	var event Envelope
	if err := json.Unmarshal(msg.Data(), &event); err != nil {
		_ = msg.Term()
		return false
	}
	trace := logging.ParseCorrelation(msg.Headers().Values(logging.CorrelationHeader))
	delivery := app.WithRequestLogger(context.WithValue(ctx, logging.CorrelationKey{}, trace), c.logger)
	attempt, cancel := context.WithTimeout(delivery, 5*time.Second)
	defer cancel()
	if err := handle(attempt, event.AggregateID); err != nil {
		logging.Logger(delivery).Warn("handle "+kind, zap.Stringer("entityId", event.AggregateID), zap.Error(err))
		_ = msg.NakWithDelay(time.Second)
		return true
	}
	_ = msg.Ack()
	return false
}
