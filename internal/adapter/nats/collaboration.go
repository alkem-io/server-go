package nats

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

func (c *Client) kindMessages(ctx context.Context, kind, durable string, from uint64) (jetstream.MessagesContext, uint64, time.Duration, error) {
	cfg := jetstream.ConsumerConfig{FilterSubject: subjectPrefix + kind + ".*", AckPolicy: jetstream.AckExplicitPolicy}
	var consumer jetstream.Consumer
	var err error
	switch {
	case durable != "":
		// JetStream cannot change a durable's delivery policy, so a durable that exists is used as it is.
		cfg.Durable, cfg.DeliverPolicy = durable, jetstream.DeliverNewPolicy
		if consumer, err = c.js.Consumer(ctx, StreamName, durable); errors.Is(err, jetstream.ErrConsumerNotFound) {
			consumer, err = c.js.CreateConsumer(ctx, StreamName, cfg)
		}
	case from == 0:
		cfg.DeliverPolicy = jetstream.DeliverNewPolicy
		consumer, err = c.js.CreateConsumer(ctx, StreamName, cfg)
	default:
		cfg.DeliverPolicy, cfg.OptStartSeq = jetstream.DeliverByStartSequencePolicy, from
		consumer, err = c.js.CreateConsumer(ctx, StreamName, cfg)
	}
	if err != nil {
		return nil, from, 0, err
	}
	messages, err := consumer.Messages()
	return messages, consumer.CachedInfo().Delivered.Stream + 1, consumer.CachedInfo().Config.AckWait, err
}

const (
	kindRetryFirst = time.Second
	kindRetryMax   = 30 * time.Second
)

// kindRetryDelay is how long a fact whose handling failed waits before it is delivered again, given how many times it has
// been delivered: a second after the first, twice as long after each next, half a minute from the sixth on. The fact is
// delivered again for as long as it fails; only the pace slows, so a fact that cannot be handled, such as one whose
// handler needs a service that is down, does not keep that service busy once a second.
func kindRetryDelay(delivered uint64) time.Duration {
	return min(kindRetryFirst<<min(delivered-1, 5), kindRetryMax)
}

func deliveries(msg jetstream.Msg) uint64 {
	if meta, err := msg.Metadata(); err == nil {
		return meta.NumDelivered
	}
	return 1
}

// ConsumeKind hands each fact to handle and acknowledges it after handle succeeds. A fact whose handling fails is
// delivered again, ever more slowly (kindRetryDelay). handle's context ends when the consumer's own acknowledgement deadline
// (its AckWait) does: the broker delivers the fact again after that, and a handler that is still asking a service that does
// not answer would otherwise hold this loop, and every later fact, until the service stops.
// Both kinds of consumer start with the facts published after they are created; an ephemeral one resumes from its last
// position, a durable one keeps its own.
func (c *Client) ConsumeKind(ctx context.Context, kind, durable string, handle func(context.Context, Envelope) error) (func(), error) {
	messages, next, ackWait, err := c.kindMessages(ctx, kind, durable, 0)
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
				messages, _, ackWait, err = c.kindMessages(ctx, kind, durable, from)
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
				handled, cancel := context.WithTimeout(delivery, ackWait)
				handleErr := handle(handled, event)
				cancel()
				if handleErr != nil {
					logging.Logger(delivery).Warn("handle "+kind, zap.Stringer("entityId", event.AggregateID), zap.Error(handleErr))
					retry = !errors.Is(handleErr, errInvalidFact)
					if retry {
						_ = msg.NakWithDelay(kindRetryDelay(deliveries(msg)))
					} else {
						_ = msg.Term()
					}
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

var errInvalidFact = errors.New("invalid fact payload")

func (e Envelope) AccessScope() (domain.AccessScope, error) {
	var scope domain.AccessScope
	err := json.Unmarshal(e.Payload, &scope)
	scope.ID = e.AggregateID
	if err != nil || !scope.Valid() {
		return domain.AccessScope{}, errInvalidFact
	}
	return scope, nil
}
