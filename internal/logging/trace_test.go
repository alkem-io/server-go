package logging_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/logging"
)

func TestRequestTrace(t *testing.T) {
	const parent = "0af7651916cd43dd8448eb211c80319c"
	spans := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans), sdktrace.WithSampler(sdktrace.AlwaysSample()))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetTracerProvider(previous)
	})

	var output bytes.Buffer
	var forwarded http.Header
	router := chi.NewRouter()
	router.Use(logging.HTTP(logging.New(&output, "core", logging.Settings{}), false))
	router.Get("/items/{id}", func(w http.ResponseWriter, r *http.Request) {
		logging.SetGraphQLOperation(r.Context(), "", []zap.Field{zap.String("operationName", "PostDetail")})
		_, sql := logging.SQLSpan(r.Context(), "GetItem")
		logging.EndSQLSpan(sql, nil)
		out := httptest.NewRequestWithContext(r.Context(), http.MethodGet, "http://file/", http.NoBody)
		logging.ForwardCorrelation(out)
		forwarded = out.Header
		w.WriteHeader(http.StatusInternalServerError)
	})
	router.Get("/healthz", func(http.ResponseWriter, *http.Request) {})

	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/items/person@example.test?q=secret", http.NoBody)
	request.Header.Set("Traceparent", "00-"+parent+"-b7ad6b7169203331-01")
	request.Header.Set("User-Agent", "agent")
	router.ServeHTTP(httptest.NewRecorder(), request)
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", http.NoBody))

	ended := spans.Ended()
	require.Len(t, ended, 2)
	sql, server := ended[0], ended[1]
	require.Equal(t, "GetItem", sql.Name())
	require.Equal(t, server.SpanContext().SpanID(), sql.Parent().SpanID())
	require.Equal(t, "GET /items/{id} PostDetail", server.Name())
	require.Equal(t, parent, server.SpanContext().TraceID().String())
	require.Contains(t, forwarded.Get("Traceparent"), parent)
	require.Contains(t, output.String(), `"trace_id":"`+parent+`"`)
	keys := make([]string, 0, len(server.Attributes()))
	for _, attribute := range server.Attributes() {
		keys = append(keys, string(attribute.Key))
	}
	require.ElementsMatch(t, []string{"correlationId", "http.request.method", "http.route", "http.response.status_code", "outcome"}, keys)
}

func TestTraceParentRoundTrip(t *testing.T) {
	require.Nil(t, logging.TraceParent(t.Context()))
	const value = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	ctx := logging.WithTraceParent(t.Context(), value)
	require.NotNil(t, logging.TraceParent(ctx))
	require.Equal(t, value, *logging.TraceParent(ctx))
	for _, invalid := range []string{"", "opaque", "00-00000000000000000000000000000000-b7ad6b7169203331-01"} {
		require.Nil(t, logging.TraceParent(logging.WithTraceParent(t.Context(), invalid)))
	}
}

// A reconciliation span links each distinct valid producer once and never the span already in ctx.
func TestConsumerSpanLinksDistinctValidProducers(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans), sdktrace.WithSampler(sdktrace.AlwaysSample()))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetTracerProvider(previous)
	})
	const first = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	const second = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	ctx, ambient := provider.Tracer("test").Start(t.Context(), "ambient")
	_, span := logging.ConsumerSpan(ctx, "reconcile", first, "", "opaque", second, first)
	span.End()
	ambient.End()
	ended := spans.Ended()
	require.Len(t, ended, 2)
	linked := make([]string, 0, len(ended[0].Links()))
	for _, link := range ended[0].Links() {
		linked = append(linked, link.SpanContext.TraceID().String()+"-"+link.SpanContext.SpanID().String())
	}
	require.Equal(t, []string{"0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331", "4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7"}, linked)
}
