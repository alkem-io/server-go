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
	for ctx.Err() == nil {
		batch, err := consumer.Fetch(1, jetstream.FetchMaxWait(time.Second))
		if err != nil {
			return err
		}
		for msg := range batch.Messages() {
			var completion app.VCCompletion
			var invocation uuid.UUID
			if err = json.Unmarshal(msg.Data(), &completion); err != nil {
				err = errors.Join(app.ErrInvalidVCCompletion, err)
			} else {
				invocation = completion.InvocationID
				err = admit(ctx, completion)
			}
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
