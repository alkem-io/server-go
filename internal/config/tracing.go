package config

import (
	"context"
	"os"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/logging"
)

// StartTracing exports spans when OTEL_EXPORTER_OTLP_ENDPOINT is set. The exporter, the sampler and the resource
// attributes follow the standard OTEL_* variables. The returned function sends the remaining spans.
func StartTracing(ctx context.Context, service string, logger *zap.Logger) (func(), error) {
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		return func() {}, nil
	}
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, logging.Diagnostic("trace exporter").Wrap(err)
	}
	attributes, err := resource.New(ctx, resource.WithAttributes(attribute.String("service.name", "phoenix-"+service)),
		resource.WithFromEnv(), resource.WithTelemetrySDK())
	if err != nil {
		return nil, logging.Diagnostic("trace resource").Wrap(err)
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter), sdktrace.WithResource(attributes))
	otel.SetTracerProvider(provider)
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) { logger.Warn("trace export failed", zap.Error(err)) }))
	return func() {
		flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = provider.Shutdown(flush)
	}, nil
}
