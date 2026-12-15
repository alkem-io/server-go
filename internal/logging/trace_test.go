package logging_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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
	require.ElementsMatch(t, []string{"alkemio.client.kind", "correlationId", "http.request.method", "http.route",
		"http.response.status_code", "outcome"}, keys)
}

func TestRequestTraceClient(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans), sdktrace.WithSampler(sdktrace.AlwaysSample()))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetTracerProvider(previous)
	})
	router := chi.NewRouter()
	router.Use(logging.HTTP(zap.NewNop(), false))
	router.Get("/", func(http.ResponseWriter, *http.Request) {})

	const webview = "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Mobile Safari/537.36"
	for name, test := range map[string]struct {
		agent string
		want  map[string]string
	}{
		"android app": {webview + " AlkemioApp/0.4.0 (android; production)",
			map[string]string{"alkemio.client.kind": "app", "alkemio.client.platform": "android", "alkemio.client.version": "0.4.0"}},
		"ios app": {"Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 AlkemioApp/1.2.3-rc.1 (ios; sandbox)",
			map[string]string{"alkemio.client.kind": "app", "alkemio.client.platform": "ios", "alkemio.client.version": "1.2.3-rc.1"}},
		"browser":          {webview, map[string]string{"alkemio.client.kind": "web"}},
		"no user agent":    {"", map[string]string{"alkemio.client.kind": "web"}},
		"unknown platform": {"AlkemioApp/0.4.0 (windows; production)", map[string]string{"alkemio.client.kind": "web"}},
		"oversized version": {"AlkemioApp/" + strings.Repeat("9", 33) + " (android; production)",
			map[string]string{"alkemio.client.kind": "web"}},
		"version charset":      {"AlkemioApp/0.4.0<script> (ios; production)", map[string]string{"alkemio.client.kind": "web"}},
		"marker inside a word": {"NotAlkemioApp/0.4.0 (android; production)", map[string]string{"alkemio.client.kind": "web"}},
	} {
		t.Run(name, func(t *testing.T) {
			spans.Reset()
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
			request.Header.Set("User-Agent", test.agent)
			router.ServeHTTP(httptest.NewRecorder(), request)
			ended := spans.Ended()
			require.Len(t, ended, 1)
			got := map[string]string{}
			for _, attribute := range ended[0].Attributes() {
				if strings.HasPrefix(string(attribute.Key), "alkemio.client.") {
					got[string(attribute.Key)] = attribute.Value.AsString()
				}
				require.NotContains(t, attribute.Value.String(), "Mozilla")
			}
			require.Equal(t, test.want, got)
		})
	}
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
