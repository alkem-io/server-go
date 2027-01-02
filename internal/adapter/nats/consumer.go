package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/logging"
)

// coalescingPage is how many messages one pull of a window asks for; a window pulls page after page until it ends.
const coalescingPage = 100

// Coalescing reconciles current state once per target in a delivery window.
type Coalescing struct {
	Keys      func(app.OutboxMessage) ([]app.ReconcileTarget, error)
	Reconcile func(context.Context, []app.ReconcileTarget) (map[uuid.UUID]error, error)
	Window    time.Duration
}

// ConsumerOptions are a consumer's optional modes. Heartbeat keeps a running handler's delivery: while the handler
// runs, the broker is told the message is in progress at half its acknowledgement deadline, so a handler that runs
// past the deadline is not delivered to a second instance meanwhile.
type ConsumerOptions struct {
	Coalescing *Coalescing
	Heartbeat  bool
}

type Consumer struct {
	source      jetstream.Consumer
	capability  string
	handler     app.ConsumerHandler
	deadLetters app.DeadLetterStore
	backoff     []time.Duration
	kinds       map[string]kind.MissingSourcePolicy
	receipt     app.CommandReceiptHandler
	logger      *zap.Logger
	coalescing  Coalescing
	heartbeat   bool
}

func (c *Client) Consumer(ctx context.Context, capability string, bindings []kind.Binding, handler app.ConsumerHandler, deadLetters app.DeadLetterStore, backoff []time.Duration, options ...ConsumerOptions) (*Consumer, error) {
	if capability == "" || strings.ContainsAny(capability, ". *>\\/\t\n") || len(backoff) == 0 {
		return nil, fmt.Errorf("invalid consumer configuration")
	}
	for _, delay := range backoff {
		if delay <= 0 {
			return nil, fmt.Errorf("consumer backoff must be positive")
		}
	}
	subjects := make([]string, len(bindings))
	declared := make(map[string]kind.MissingSourcePolicy, len(bindings))
	if len(bindings) == 0 || handler == nil && len(options) == 0 {
		return nil, fmt.Errorf("consumer requires declared kinds")
	}
	for i, binding := range bindings {
		if binding.DeliverNew != bindings[0].DeliverNew {
			return nil, fmt.Errorf("consumer requires one initial delivery policy")
		}
		subjects[i] = subjectPrefix + binding.Kind + ".*"
		declared[binding.Kind] = binding.MissingSource
	}
	receipt, err := commandReceiptHandler(bindings, handler)
	if err != nil {
		return nil, err
	}
	config := jetstream.ConsumerConfig{Durable: capability, FilterSubjects: subjects, AckPolicy: jetstream.AckExplicitPolicy, MaxDeliver: -1, BackOff: backoff, MaxAckPending: 1}
	if bindings[0].DeliverNew {
		config.DeliverPolicy = jetstream.DeliverNewPolicy
	}
	coalescing, heartbeat, err := configureConsumer(&config, handler, options)
	if err != nil {
		return nil, err
	}
	source, err := c.js.CreateOrUpdateConsumer(ctx, StreamName, config)
	if err != nil {
		return nil, fmt.Errorf("create consumer %s: %w", capability, err)
	}
	return &Consumer{source: source, capability: capability, handler: handler, deadLetters: deadLetters, backoff: backoff, kinds: declared, receipt: receipt, logger: c.logger, coalescing: coalescing, heartbeat: heartbeat}, nil
}

func configureConsumer(config *jetstream.ConsumerConfig, handler app.ConsumerHandler, options []ConsumerOptions) (Coalescing, bool, error) {
	if len(options) == 0 {
		return Coalescing{}, false, nil
	}
	chosen := options[0]
	if len(options) != 1 {
		return Coalescing{}, false, fmt.Errorf("invalid consumer options")
	}
	if coalescing := chosen.Coalescing; coalescing != nil {
		if handler != nil || chosen.Heartbeat || coalescing.Keys == nil || coalescing.Reconcile == nil || coalescing.Window <= 0 {
			return Coalescing{}, false, fmt.Errorf("invalid coalescing configuration")
		}
		// Hold the pull window before starting the handler. Explicit NAKs still use the original backoff. A window
		// takes every message that arrives in it, so no count bounds how many are in flight.
		config.AckWait = coalescing.Window + max(30*time.Second, config.BackOff[0])
		config.BackOff = nil
		config.MaxAckPending = -1
		return *coalescing, false, nil
	}
	if handler == nil {
		return Coalescing{}, false, fmt.Errorf("consumer requires a handler")
	}
	return Coalescing{}, chosen.Heartbeat, nil
}

func commandReceiptHandler(bindings []kind.Binding, handler app.ConsumerHandler) (app.CommandReceiptHandler, error) {
	for _, binding := range bindings {
		if binding.MissingSource == kind.MissingSourceDestinationReceipt {
			receipt, ok := handler.(app.CommandReceiptHandler)
			if !ok {
				return nil, fmt.Errorf("consumer handler does not support receipt-only inspection")
			}
			return receipt, nil
		}
	}
	return nil, nil
}

func (c *Consumer) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		messages, err := c.source.Fetch(1, jetstream.FetchMaxWait(time.Second))
		if err != nil {
			return fmt.Errorf("fetch %s: %w", c.capability, err)
		}
		for msg := range messages.Messages() {
			if c.coalescing.Keys == nil {
				err = c.Deliver(ctx, msg)
			} else {
				err = c.deliverWindow(ctx, msg)
			}
			if err != nil {
				return err
			}
		}
		if err = messages.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) {
			return fmt.Errorf("fetch batch: %w", err)
		}
	}
	return ctx.Err()
}

func (c *Consumer) deliverWindow(ctx context.Context, first jetstream.Msg) error {
	window, cancel := context.WithTimeout(ctx, c.coalescing.Window)
	defer cancel()
	deadline, _ := window.Deadline()
	msgs := []jetstream.Msg{first}
	// FetchContext expires the broker pull early to leave time for its reply.
	for window.Err() == nil {
		more, err := c.source.Fetch(coalescingPage, jetstream.FetchContext(window))
		if err != nil {
			// FetchContext can reject an expired deadline before the context timer reports it.
			if window.Err() != nil || errors.Is(err, jetstream.ErrInvalidOption) && time.Until(deadline) <= 0 {
				break
			}
			return err
		}
		for msg := range more.Messages() {
			msgs = append(msgs, msg)
		}
		if err := more.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return c.deliver(ctx, msgs)
}

type delivery struct {
	msg         jetstream.Msg
	metadata    *jetstream.MsgMetadata
	event       app.OutboxMessage
	targets     []app.ReconcileTarget
	reason      string
	checkSource bool
}

// Deliver is the inbound boundary; domain projections belong to the application handler.
func (c *Consumer) Deliver(ctx context.Context, msg jetstream.Msg) error {
	return c.deliver(ctx, []jetstream.Msg{msg})
}

func (c *Consumer) deliver(ctx context.Context, msgs []jetstream.Msg) error {
	deliveries := make([]delivery, 0, len(msgs))
	ids := make([]int64, 0, len(msgs))
	_, checkedByHandler := c.handler.(app.RetainedSourceHandler)
	for _, msg := range msgs {
		metadata, err := msg.Metadata()
		if err != nil {
			return fmt.Errorf("delivery metadata: %w", err)
		}
		event, err := c.decode(msg)
		d := delivery{msg: msg, metadata: metadata, event: event, checkSource: !checkedByHandler || metadata.NumDelivered > 5}
		if err != nil {
			d.reason = "invalid envelope"
		} else if d.checkSource {
			ids = append(ids, event.ID)
		}
		deliveries = append(deliveries, d)
	}

	var attempts map[int64]int16
	var sourceErr error
	if len(ids) != 0 {
		attempts, sourceErr = c.deadLetters.CurrentOutboxAttempts(ctx, ids)
	}
	pending := deliveries[:0]
	for _, d := range deliveries {
		eventCtx := logging.WithLogger(logging.WithCorrelation(ctx, d.event.CorrelationID), c.logger)
		admitted, err := c.admit(eventCtx, &d, attempts, sourceErr)
		if err != nil {
			return err
		}
		if admitted {
			pending = append(pending, d)
		}
	}

	outcomes, reconcileErr := c.reconcile(logging.WithLogger(ctx, c.logger), pending)
	for _, d := range pending {
		eventCtx, span := logging.ConsumerSpan(logging.WithTraceParent(logging.WithCorrelation(ctx, d.event.CorrelationID), d.event.TraceParent), c.capability)
		err := c.finish(logging.WithLogger(eventCtx, c.logger), d, outcomes, reconcileErr)
		span.End()
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *Consumer) reconcile(ctx context.Context, pending []delivery) (map[uuid.UUID]error, error) {
	if c.coalescing.Keys == nil {
		return nil, nil
	}
	positions := map[uuid.UUID]int{}
	var targets []app.ReconcileTarget
	for _, d := range pending {
		for _, target := range d.targets {
			if i, exists := positions[target.ID]; exists {
				targets[i].Subtree = targets[i].Subtree || target.Subtree
				continue
			}
			positions[target.ID] = len(targets)
			targets = append(targets, target)
		}
	}
	if len(targets) == 0 {
		return nil, nil
	}
	ctx, span := logging.ConsumerSpan(ctx, c.capability)
	defer span.End()
	// The run ends with the deliveries' acknowledgement deadline, which is what the broker left of AckWait after the window
	// (AckWait is the window plus the longer of 30 s and the first backoff): after it the broker delivers these facts
	// again, and a run still writing would lay older content over what the next run wrote. A run that cannot finish in
	// time fails its targets, and their facts are delivered again.
	ctx, cancel := context.WithTimeout(ctx, c.source.CachedInfo().Config.AckWait-c.coalescing.Window)
	defer cancel()
	return c.coalescing.Reconcile(ctx, targets)
}

// admit keeps the attempt, supersession and invalid-input decisions attached to each physical message.
func (c *Consumer) admit(ctx context.Context, d *delivery, attempts map[int64]int16, readErr error) (bool, error) {
	if d.reason != "" {
		return true, nil
	}
	if d.checkSource {
		if readErr != nil {
			return false, d.msg.NakWithDelay(c.delay(d.metadata.NumDelivered))
		}
		ack, reason := c.checkSource(ctx, d.event, attempts)
		if ack {
			return false, d.msg.DoubleAck(ctx)
		}
		if reason != "" {
			d.event, d.reason = app.OutboxMessage{CorrelationID: d.event.CorrelationID, TraceParent: d.event.TraceParent}, reason
			return true, nil
		}
	}
	if d.metadata.NumDelivered > 5 {
		d.reason = "delivery limit exceeded"
		return true, nil
	}
	if c.coalescing.Keys != nil {
		keys, err := c.coalescing.Keys(d.event)
		if err != nil || len(keys) == 0 || slices.ContainsFunc(keys, func(key app.ReconcileTarget) bool { return key.ID == uuid.Nil }) {
			d.reason = "handler failed"
		} else {
			d.targets = keys
		}
	}
	return true, nil
}

func (c *Consumer) finish(ctx context.Context, d delivery, outcomes map[uuid.UUID]error, reconcileErr error) error {
	if d.reason == "" {
		d.reason = "handler failed"
		if c.coalescing.Keys == nil {
			ack, retry, reason := retainedOutcome(c.handle(ctx, d))
			switch {
			case ack:
				return d.msg.DoubleAck(ctx)
			case retry:
				return d.msg.NakWithDelay(c.delay(d.metadata.NumDelivered))
			case reason != "":
				d.event, d.reason = app.OutboxMessage{CorrelationID: d.event.CorrelationID, TraceParent: d.event.TraceParent}, reason
			}
		} else if reconcileErr == nil && !slices.ContainsFunc(d.targets, func(target app.ReconcileTarget) bool { return outcomes[target.ID] != nil }) {
			return d.msg.DoubleAck(ctx)
		}
	}
	if d.metadata.NumDelivered >= 5 {
		return c.quarantine(ctx, d.msg, d.metadata, d.event, d.reason)
	}
	return d.msg.NakWithDelay(c.delay(d.metadata.NumDelivered))
}

// handle runs the handler on one delivery; with a heartbeat it reports the message in progress until the handler returns.
func (c *Consumer) handle(ctx context.Context, d delivery) error {
	if !c.heartbeat {
		return c.handler.Handle(ctx, d.event)
	}
	stop, beating := make(chan struct{}), make(chan struct{})
	defer func() {
		close(stop)
		<-beating
	}()
	go func() {
		defer close(beating)
		// Half the deadline the broker applied; with a backoff list that is the list's first delay, the shortest one.
		ticker := time.NewTicker(c.source.CachedInfo().Config.AckWait / 2)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if err := d.msg.InProgress(); err != nil {
					c.logger.Warn("consumer progress report failed", zap.String("capability", c.capability),
						zap.Int64("outboxID", d.event.ID), zap.Error(err))
				}
			}
		}
	}()
	return c.handler.Handle(ctx, d.event)
}

// A handler that reads its source in its own transaction reports the same outcomes as checkSource.
func retainedOutcome(err error) (ack, retry bool, reason string) {
	switch {
	case err == nil || errors.Is(err, app.ErrOutboxAttemptStale):
		return true, false, ""
	case errors.Is(err, app.ErrOutboxSourceRead):
		return false, true, ""
	case errors.Is(err, app.ErrOutboxSourceMissing):
		return false, false, "missing source row"
	case errors.Is(err, app.ErrOutboxAttemptFuture):
		return false, false, "invalid redelivery"
	default:
		return false, false, ""
	}
}

func (c *Consumer) checkSource(ctx context.Context, event app.OutboxMessage, attempts map[int64]int16) (bool, string) {
	current, present := attempts[event.ID]
	if !present {
		applied, receiptErr := c.receiptApplied(ctx, event)
		if applied {
			return true, ""
		}
		reason := "missing source row"
		if receiptErr != nil {
			reason += fmt.Sprintf("; receipt check failed: %v", receiptErr)
		}
		return false, reason
	}
	if current > event.Redelivery {
		return true, ""
	}
	if current < event.Redelivery {
		return false, "invalid redelivery"
	}
	return false, ""
}

func (c *Consumer) receiptApplied(ctx context.Context, event app.OutboxMessage) (bool, error) {
	if c.kinds[event.Kind] != kind.MissingSourceDestinationReceipt {
		return false, nil
	}
	applied, err := c.receipt.AppliedReceipt(ctx, event)
	if err != nil {
		app.RequestLogger(ctx).Warn("command receipt check failed", zap.Int64("outboxID", event.ID), zap.String("kind", event.Kind), zap.String("capability", c.capability), zap.Error(err))
		return false, err
	}
	if !applied {
		return false, nil
	}
	app.RequestLogger(ctx).Info("command receipt applied", zap.Int64("outboxID", event.ID), zap.String("kind", event.Kind), zap.String("capability", c.capability), zap.String("outcome", "applied"))
	return true, nil
}
func (c *Consumer) delay(delivered uint64) time.Duration {
	for index, delay := range c.backoff {
		if delivered <= uint64(index+1) {
			return delay
		}
	}
	return c.backoff[len(c.backoff)-1]
}
func (c *Consumer) quarantine(ctx context.Context, msg jetstream.Msg, metadata *jetstream.MsgMetadata, event app.OutboxMessage, reason string) error {
	deadLetter := app.DeadLetter{Capability: c.capability, Message: event, Subject: msg.Subject(), Stream: metadata.Stream, Sequence: metadata.Sequence.Stream, Error: reason}
	if err := c.deadLetters.DeadLetter(ctx, deadLetter); err != nil {
		// The unbounded broker redelivers after the backoff, even if the audit DB is down.
		if nakErr := msg.NakWithDelay(c.delay(metadata.NumDelivered)); nakErr != nil {
			return fmt.Errorf("retry dead letter: %w", nakErr)
		}
		return nil
	}
	return msg.DoubleAck(ctx)
}

func (c *Consumer) decode(msg jetstream.Msg) (app.OutboxMessage, error) {
	var envelope Envelope
	if err := json.Unmarshal(msg.Data(), &envelope); err != nil {
		return app.OutboxMessage{}, domain.ErrInvalid
	}
	text := msg.Headers().Get(RedeliveryHeader)
	redelivery, err := strconv.ParseInt(text, 10, 16)
	if err != nil {
		return app.OutboxMessage{}, domain.ErrInvalid
	}
	return app.OutboxMessage{ID: envelope.OutboxID, Kind: envelope.Kind, AggregateID: envelope.AggregateID, Payload: envelope.Payload,
		CreatedAt: envelope.CreatedAt, Redelivery: int16(redelivery), CorrelationID: logging.ParseCorrelation(msg.Headers().Values(logging.CorrelationHeader)),
		TraceParent: msg.Headers().Get(logging.TraceParentHeader)}, nil
}
