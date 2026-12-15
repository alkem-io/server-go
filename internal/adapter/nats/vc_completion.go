package nats

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

const VCCompletionSubject = "alkemio.ai.engine.completion"

func (c *Client) VCCompletionConsumer(ctx context.Context) (jetstream.Consumer, error) {
	return c.js.CreateOrUpdateConsumer(ctx, StreamName, jetstream.ConsumerConfig{
		Durable: "vc-engine-completion", FilterSubject: VCCompletionSubject, AckPolicy: jetstream.AckExplicitPolicy, MaxAckPending: 1,
	})
}

func (c *Client) RunVCCompletions(ctx context.Context, consumer jetstream.Consumer, admit func(context.Context, app.VCCompletion) error) error {
	return c.runVCCompletions(ctx, consumer, func(ctx context.Context, data []byte) (uuid.UUID, error) {
		var completion app.VCCompletion
		if err := json.Unmarshal(data, &completion); err != nil {
			return uuid.Nil, errors.Join(app.ErrInvalidVCCompletion, err)
		}
		return completion.InvocationID, admit(ctx, completion)
	})
}

const VCIngestionCompletionSubject = "alkemio.ai.ingest.completion"

func (c *Client) VCIngestionCompletionConsumer(ctx context.Context) (jetstream.Consumer, error) {
	return c.js.CreateOrUpdateConsumer(ctx, StreamName, jetstream.ConsumerConfig{
		Durable: "vc-ingestion-completion", FilterSubject: VCIngestionCompletionSubject, AckPolicy: jetstream.AckExplicitPolicy, MaxAckPending: 1,
	})
}

func (c *Client) RunVCIngestionCompletions(ctx context.Context, consumer jetstream.Consumer, admit func(context.Context, app.VCIngestionCompletion) error) error {
	return c.runVCCompletions(ctx, consumer, func(ctx context.Context, data []byte) (uuid.UUID, error) {
		var completion app.VCIngestionCompletion
		if err := json.Unmarshal(data, &completion); err != nil {
			return uuid.Nil, errors.Join(app.ErrInvalidVCCompletion, err)
		}
		return completion.InvocationID, admit(ctx, completion)
	})
}

func (c *Client) runVCCompletions(ctx context.Context, consumer jetstream.Consumer, admit func(context.Context, []byte) (uuid.UUID, error)) error {
	for ctx.Err() == nil {
		batch, err := consumer.Fetch(1, jetstream.FetchMaxWait(time.Second))
		if err != nil {
			return err
		}
		for msg := range batch.Messages() {
			invocation, err := admit(ctx, msg.Data())
			switch {
			case errors.Is(err, app.ErrInvalidVCCompletion):
				c.warnVCCompletion("invalid VC completion", msg, invocation, err)
				err = msg.Term()
			case err != nil:
				c.warnVCCompletion("VC completion admission failed", msg, invocation, err)
				err = msg.NakWithDelay(time.Second)
			default:
				err = msg.DoubleAck(ctx)
			}
			if err != nil {
				return err
			}
		}
		if err := batch.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) {
			return err
		}
	}
	return ctx.Err()
}

func (c *Client) warnVCCompletion(message string, msg jetstream.Msg, invocation uuid.UUID, err error) {
	fields := []zap.Field{logging.ErrorDetails(err)}
	if invocation != uuid.Nil {
		fields = append(fields, zap.Stringer("invocationId", invocation))
	}
	if metadata, err := msg.Metadata(); err == nil {
		fields = append(fields, zap.Uint64("streamSequence", metadata.Sequence.Stream))
	}
	c.logger.Warn(message, fields...)
}
