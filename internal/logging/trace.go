package logging

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

var (
	traceID         = regexp.MustCompile(`^[0-9a-f]{32}$`)
	traceContext    propagation.TraceContext
	requestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "http_request_duration_seconds", Help: "Duration of completed HTTP requests, without WebSockets and probes.",
		Buckets: prometheus.DefBuckets,
	}, []string{"method", "route", "status", "outcome"})
)

func startSpan(ctx context.Context, name string, kind trace.SpanKind, attributes ...attribute.KeyValue) (context.Context, trace.Span) {
	if id := CorrelationID(ctx); id != nil {
		attributes = append(attributes, attribute.String("correlationId", id.String()))
	}
	return otel.Tracer("phoenix").Start(ctx, name, trace.WithSpanKind(kind), trace.WithAttributes(attributes...))
}

// ConsumerSpan traces one delivered event. Its correlationId is the one on the request that produced the event.
func ConsumerSpan(ctx context.Context, consumer string) (context.Context, trace.Span) {
	return startSpan(ctx, "consume "+consumer, trace.SpanKindConsumer, attribute.String("messaging.system", "nats"))
}

// SQLSpan traces a statement by its name inside a traced request or event.
func SQLSpan(ctx context.Context, statement string) (context.Context, trace.Span) {
	if parent := trace.SpanFromContext(ctx); !parent.IsRecording() {
		return ctx, nil
	}
	return otel.Tracer("phoenix").Start(ctx, statement, trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("db.system", "postgresql")))
}

func EndSQLSpan(span trace.Span, err error) {
	if span == nil {
		return
	}
	if err != nil {
		span.SetStatus(codes.Error, "")
	}
	span.End()
}

func probe(method, path string) bool {
	return method == http.MethodGet && slices.Contains([]string{"/live", "/health", "/healthz", "/metrics"}, path)
}

// The mobile app appends "AlkemioApp/<version> (<platform>; <environment>)" to its WebView user agent. Only a bounded
// version and a known platform count, so a forged agent cannot put a long or unbounded value on a span.
var appMarker = regexp.MustCompile(`\bAlkemioApp/([0-9A-Za-z.+-]{1,32}) \((android|ios);`)

// clientAttributes says whether the request came from the mobile app or a browser, and for the app its platform and
// version. The user agent itself is never recorded.
func clientAttributes(userAgent string) []attribute.KeyValue {
	match := appMarker.FindStringSubmatch(userAgent)
	if match == nil {
		return []attribute.KeyValue{attribute.String("alkemio.client.kind", "web")}
	}
	return []attribute.KeyValue{attribute.String("alkemio.client.kind", "app"),
		attribute.String("alkemio.client.platform", match[2]), attribute.String("alkemio.client.version", match[1])}
}

// requestSpan leaves out probes and WebSockets, whose duration is the connection's. The span carries no client address,
// header, path or query; of the user agent it keeps only the client kind, platform and version.
func requestSpan(ctx context.Context, r *http.Request) (context.Context, trace.Span) {
	if probe(r.Method, r.URL.Path) || strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return ctx, nil
	}
	return startSpan(traceContext.Extract(ctx, propagation.HeaderCarrier(r.Header)), "request", trace.SpanKindServer,
		clientAttributes(r.UserAgent())...)
}

// traceField keeps the id of a trace the sampler dropped: the other services log the same one.
func traceField(span trace.Span) zap.Field {
	if span == nil || !span.SpanContext().IsValid() {
		return zap.Skip()
	}
	return zap.String("trace_id", span.SpanContext().TraceID().String())
}

func (r *request) observe(started time.Time, route, outcome string) {
	status := r.writer.status
	if !probe(r.method, route) && status != http.StatusSwitchingProtocols {
		requestDuration.WithLabelValues(r.method, route, strconv.Itoa(status), outcome).Observe(time.Since(started).Seconds())
	}
	if r.span == nil {
		return
	}
	name := r.method + " " + route
	for _, field := range r.operation {
		if field.Key == "operationName" && safeStringField(field) {
			name += " " + field.String
		}
	}
	r.span.SetName(name)
	r.span.SetAttributes(attribute.String("http.request.method", r.method), attribute.String("http.route", route),
		attribute.Int("http.response.status_code", status), attribute.String("outcome", outcome))
	if outcome != "success" {
		r.span.SetStatus(codes.Error, "")
	}
	r.span.End()
}
