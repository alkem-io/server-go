package nats

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	natsgo "github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

// livePrefix keeps loss-tolerant signals out of the ALKEMIO stream: core NATS hands them to current followers only (P3).
const livePrefix = "live."

func (c *Client) Signal(topic string, key uuid.UUID, body json.RawMessage) {
	if err := c.conn.Publish(livePrefix+topic+"."+key.String(), body); err != nil {
		c.logger.Warn("live signal failed", zap.String("topic", topic), zap.Error(err))
	}
}

func (c *Client) FollowSignal(ctx context.Context, topic string, key uuid.UUID) (<-chan json.RawMessage, error) {
	return c.follow(ctx, livePrefix+topic+"."+key.String())
}

// FollowFact delivers the payload of each fact the relay publishes for kind on aggregate.
func (c *Client) FollowFact(ctx context.Context, kind string, aggregate uuid.UUID) (<-chan json.RawMessage, error) {
	return c.follow(ctx, subject(kind, aggregate))
}

// ConfigurationChanges observes committed edits on each Core and refreshes after a broker reconnect.
func (c *Client) ConfigurationChanges(ctx context.Context, kind string, aggregate uuid.UUID) (<-chan json.RawMessage, <-chan natsgo.Status, error) {
	connected := c.conn.StatusChanged(natsgo.CONNECTED)
	facts, err := c.FollowFact(ctx, kind, aggregate)
	if err == nil {
		err = c.conn.FlushTimeout(5 * time.Second)
	}
	return facts, connected, err
}

// follow is one plain subscription for ctx's lifetime: NATS interest routing carries an event only to pods following it.
func (c *Client) follow(ctx context.Context, subject string) (<-chan json.RawMessage, error) {
	events, done := make(chan json.RawMessage), ctx.Done()
	subscription, err := c.conn.Subscribe(subject, func(msg *natsgo.Msg) {
		var envelope Envelope
		if json.Unmarshal(msg.Data, &envelope) != nil || envelope.Version == 0 { // a signal's body is no versioned envelope
			envelope.Payload = msg.Data
		}
		select {
		case events <- envelope.Payload:
		case <-done:
		}
	})
	if err != nil {
		return nil, fmt.Errorf("follow %s: %w", subject, err)
	}
	context.AfterFunc(ctx, func() { _ = subscription.Unsubscribe() })
	return events, nil
}
