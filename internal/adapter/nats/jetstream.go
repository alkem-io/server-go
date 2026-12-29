package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

const StreamName = "ALKEMIO"
const subjectPrefix = "alkemio."
const OutboxIDHeader = "Alkemio-Outbox-Id"
const RedeliveryHeader = "Alkemio-Outbox-Redelivery"

type Envelope struct {
	Version     int             `json:"v"`
	Kind        string          `json:"kind"`
	AggregateID uuid.UUID       `json:"aggregate_id"`
	OutboxID    int64           `json:"outbox_id,string"`
	CreatedAt   time.Time       `json:"created_at"`
	Payload     json.RawMessage `json:"payload"`
}

type Client struct {
	conn   *natsgo.Conn
	js     jetstream.JetStream
	logger *zap.Logger
}

func Connect(ctx context.Context, url string, logger *zap.Logger) (*Client, error) {
	conn, err := natsgo.Connect(url, natsgo.Timeout(5*time.Second), natsgo.MaxReconnects(-1), natsgo.ReconnectWait(time.Second),
		natsgo.DisconnectErrHandler(func(_ *natsgo.Conn, err error) { logger.Warn("nats disconnected", zap.Error(err)) }),
		natsgo.ReconnectHandler(func(_ *natsgo.Conn) { logger.Info("nats reconnected") }))
	if err != nil {
		switch {
		case errors.Is(err, natsgo.ErrNoServers):
			err = logging.Diagnostic("no NATS servers available").Annotate(err)
		case errors.Is(err, natsgo.ErrAuthorization):
			err = logging.Diagnostic("NATS authentication rejected").Annotate(err)
		}
		return nil, logging.Diagnostic("connect nats").Wrap(err)
	}
	js, err := jetstream.New(conn)
	if err == nil {
		_, err = js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{Name: StreamName, Subjects: []string{subjectPrefix + ">"}, Storage: jetstream.FileStorage, Retention: jetstream.LimitsPolicy, Duplicates: 2 * time.Minute, AllowMsgTTL: true})
	}
	if err != nil {
		conn.Close()
		return nil, logging.Diagnostic("initialize jetstream").Wrap(err)
	}
	logger.Info("nats connected")
	return &Client{conn: conn, js: js, logger: logger}, nil
}

// Close writes what the client still buffers to the server and closes the connection. It waits for no round trip:
// nats.go refuses a flush under a context without a deadline, and a shutdown has none.
func (c *Client) Close(context.Context) error {
	c.conn.Close()
	return nil
}
func (c *Client) Ready(ctx context.Context) error { _, err := c.js.Stream(ctx, StreamName); return err }

func (c *Client) Publish(ctx context.Context, event app.OutboxMessage) error {
	body, err := json.Marshal(Envelope{Version: 1, Kind: event.Kind, AggregateID: event.AggregateID, OutboxID: event.ID, CreatedAt: event.CreatedAt.UTC(), Payload: event.Payload})
	if err != nil {
		return fmt.Errorf("encode outbox %d: %w", event.ID, err)
	}
	msg := natsgo.NewMsg(subject(event.Kind, event.AggregateID))
	msg.Data = body
	msg.Header.Set(natsgo.MsgIdHdr, strconv.FormatInt(event.ID, 10)+":"+strconv.FormatInt(int64(event.Redelivery), 10))
	msg.Header.Set(RedeliveryHeader, strconv.FormatInt(int64(event.Redelivery), 10))
	msg.Header.Set(OutboxIDHeader, strconv.FormatInt(event.ID, 10))
	if event.CorrelationID != nil {
		msg.Header.Set(logging.CorrelationHeader, event.CorrelationID.String())
	}
	if event.TraceParent != "" {
		msg.Header.Set(logging.TraceParentHeader, event.TraceParent)
	}
	var options []jetstream.PublishOpt
	if !event.ExpiresAt.IsZero() {
		remaining := time.Until(event.ExpiresAt)
		if remaining <= 0 {
			return fmt.Errorf("outbox %d has crossed its broker deadline", event.ID)
		}
		options = append(options, jetstream.WithMsgTTL(remaining))
	}
	if _, err = c.js.PublishMsg(ctx, msg, options...); err != nil {
		return fmt.Errorf("jetstream publish: %w", err)
	}
	return nil
}

func subject(kind string, aggregate uuid.UUID) string {
	return subjectPrefix + kind + "." + aggregate.String()
}
