package logging

import (
	"context"
	"net/http"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/propagation"
	"go.uber.org/zap"
)

const CorrelationHeader = "X-Correlation-ID"
const RequestHeader = "X-Request-ID"
const TraceParentHeader = "traceparent"

type CorrelationKey struct{}
type loggerKey struct{}

func WithCorrelation(ctx context.Context, id *uuid.UUID) context.Context {
	return context.WithValue(ctx, CorrelationKey{}, id)
}

func CorrelationID(ctx context.Context) *uuid.UUID {
	id, _ := ctx.Value(CorrelationKey{}).(*uuid.UUID)
	return id
}

func ParseCorrelation(values []string) *uuid.UUID {
	if len(values) != 1 {
		return nil
	}
	id, err := uuid.Parse(values[0])
	if err != nil || id == uuid.Nil || id.String() != values[0] {
		return nil
	}
	return &id
}

func ForwardCorrelation(req *http.Request) {
	if id := CorrelationID(req.Context()); id != nil {
		req.Header.Set(CorrelationHeader, id.String())
	}
	traceContext.Inject(req.Context(), propagation.HeaderCarrier(req.Header))
}

// TraceParent is the W3C traceparent of the span in ctx, or nil when ctx carries none. The outbox stores it so the
// consumer of an event continues the trace of the request that produced it.
func TraceParent(ctx context.Context) *string {
	carrier := propagation.MapCarrier{}
	traceContext.Inject(ctx, carrier)
	if value := carrier.Get(TraceParentHeader); value != "" {
		return &value
	}
	return nil
}

// WithTraceParent makes the span a traceparent names the parent of the next span started from ctx. An empty or
// malformed value leaves ctx unchanged.
func WithTraceParent(ctx context.Context, value string) context.Context {
	if value == "" {
		return ctx
	}
	return traceContext.Extract(ctx, propagation.MapCarrier{TraceParentHeader: value})
}

func WithLogger(ctx context.Context, logger *zap.Logger) context.Context {
	if id := CorrelationID(ctx); id != nil {
		logger = logger.With(zap.Stringer("correlationId", *id))
	}
	return context.WithValue(ctx, loggerKey{}, logger)
}

func Logger(ctx context.Context) *zap.Logger {
	return LoggerOr(ctx, nil)
}

func LoggerOr(ctx context.Context, fallback *zap.Logger) *zap.Logger {
	if logger, ok := ctx.Value(loggerKey{}).(*zap.Logger); ok {
		return logger
	}
	if fallback != nil {
		return fallback
	}
	return zap.L()
}
