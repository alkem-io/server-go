package logging

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const ErrorHeader = "X-Error-ID"

var legacyRequestID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type requestKey struct{}

type request struct {
	writer        *response
	action        string
	route         string
	method        string
	operation     []zap.Field
	graphqlError  atomic.Bool
	graphqlErrors atomic.Pointer[graphQLFailure]
	timing        *RequestTiming
	span          trace.Span
}

func HTTP(logger *zap.Logger, trusted bool) func(http.Handler) http.Handler {
	access := accessLogger(logger)
	core, _ := logger.Core().(safeCore)
	profile := core.service == "core" && core.requestTiming && access.Core().Enabled(zap.InfoLevel)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if state, ok := ctx.Value(requestKey{}).(*request); ok {
				next.ServeHTTP(w, r)
				if route := chi.RouteContext(ctx); state.route == "" && route != nil {
					state.route = route.RoutePattern()
				}
				return
			}
			started := time.Now()
			id := uuid.New()
			wireID, wireUUID := id.String(), &id
			if values := r.Header.Values(RequestHeader); len(values) == 1 && legacyRequestID.MatchString(values[0]) {
				wireID, wireUUID = values[0], ParseCorrelation(values)
			}
			correlation := uuid.NewSHA1(uuid.NameSpaceURL, []byte("alkemio:request-id:"+wireID))
			if trusted {
				if inherited := ParseCorrelation(r.Header.Values(CorrelationHeader)); inherited != nil {
					correlation = *inherited
				}
			}
			w.Header().Set(RequestHeader, wireID)
			state := &request{writer: &response{ResponseWriter: w}, method: methodName(r.Method)}
			if profile && !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
				state.timing = &RequestTiming{}
			}
			if chi.RouteContext(ctx) == nil {
				route := chi.NewRouteContext()
				route.Routes, _ = next.(chi.Routes)
				ctx = context.WithValue(ctx, chi.RouteCtxKey, route)
			}
			ctx = WithCorrelation(context.WithValue(ctx, requestKey{}, state), &correlation)
			requestFields := []zap.Field{zap.Stringer("requestId", id)}
			if wireUUID != nil {
				requestFields = append(requestFields, zap.Stringer("httpRequestId", *wireUUID))
			}
			ctx, state.span = requestSpan(ctx, r)
			requestFields = append(requestFields, traceField(state.span))
			ctx = WithLogger(ctx, logger.With(requestFields...))
			defer func() { state.finish(ctx, access, requestFields, started, recover()) }()
			next.ServeHTTP(state.writer, r.WithContext(ctx))
		})
	}
}

func (r *request) finish(ctx context.Context, access *zap.Logger, requestFields []zap.Field, started time.Time, panicValue any) {
	w := r.writer
	panicErr, _ := panicValue.(error)
	abortRequested := errors.Is(panicErr, http.ErrAbortHandler)
	aborted := panicValue != nil && (abortRequested || w.status != 0)
	if panicValue != nil && !aborted {
		w.WriteHeader(http.StatusInternalServerError)
	}
	route := cmp.Or(r.route, Route(ctx))
	action := cmp.Or(r.action, route)
	if w.status == 0 && !aborted {
		w.status = http.StatusOK
	}
	outcome := "success"
	switch {
	case aborted:
		outcome = "aborted"
	case w.failureID != uuid.Nil || r.graphqlError.Load():
		outcome = "error"
	}
	r.logFailure(ctx, route, panicValue, abortRequested)
	r.logCompletion(ctx, access, requestFields, started, action, route, outcome)
	r.observe(started, route, outcome)
	if aborted {
		panic(http.ErrAbortHandler)
	}
}

func (r *request) logFailure(ctx context.Context, route string, panicValue any, abortRequested bool) {
	w := r.writer
	// The signed-in probe uses unauthenticated as a normal result.
	expectedProbe := r.method == http.MethodGet && route == "/api/auth/oidc/id-token-hint" &&
		w.status == http.StatusUnauthorized && w.code == "unauthenticated" && panicValue == nil
	if w.failureID == uuid.Nil || r.graphqlError.Load() || expectedProbe {
		return
	}
	fields := []zap.Field{zap.String("code", w.code), zap.Stringer("errorId", w.failureID),
		zap.Int("status", w.status), zap.String("route", route), zap.String("method", r.method)}
	if panicValue != nil {
		const detail = Diagnostic("HTTP handler panicked")
		var diagnostic error = detail
		if !abortRequested {
			diagnostic = RecoveredPanic(detail)
		}
		fields = append(fields, ErrorDetails(diagnostic))
	}
	Logger(ctx).Named("nest-filter").Error("request failed", fields...)
}

func (r *request) logCompletion(ctx context.Context, access *zap.Logger, requestFields []zap.Field, started time.Time, action, route, outcome string) {
	if probe(r.method, action) {
		return
	}
	fields := make([]zap.Field, 0, 7+len(requestFields)+len(r.operation))
	fields = append(fields, requestFields...)
	fields = append(fields, zap.Stringer("correlationId", *CorrelationID(ctx)),
		zap.String("action", action), zap.String("route", route), zap.String("method", r.method),
		zap.Int("status", r.writer.status), zap.String("outcome", outcome),
		zap.Float64("elapsed", float64(time.Since(started))/float64(time.Millisecond)))
	fields = append(fields, r.operation...)
	var failures graphQLFailures
	for failure := r.graphqlErrors.Load(); failure != nil; failure = failure.next {
		failures = append(failures, failure)
	}
	if len(failures) != 0 {
		slices.Reverse(failures)
		fields = append(fields, zap.Int("errorCount", len(failures)), zap.Array("graphqlErrors", failures))
	}
	if r.timing != nil {
		fields = append(fields, zap.Object("timing", r.timing))
	}
	access.Info("request completed", fields...)
}

func methodName(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
		http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	default:
		return "OTHER"
	}
}

func Route(ctx context.Context) string {
	if route := chi.RouteContext(ctx); route != nil {
		return cmp.Or(route.RoutePattern(), "unmatched")
	}
	return "unmatched"
}

func Method(ctx context.Context) string {
	if state, ok := ctx.Value(requestKey{}).(*request); ok {
		return state.method
	}
	return ""
}

func SetGraphQLOperation(ctx context.Context, action string, fields []zap.Field) {
	if state, ok := ctx.Value(requestKey{}).(*request); ok && state.writer.status == 0 {
		state.action, state.operation = action, fields
	}
}

func WebSocketAccepted(ctx context.Context) {
	if state, ok := ctx.Value(requestKey{}).(*request); ok {
		state.writer.status = http.StatusSwitchingProtocols
	}
}

// GraphQLSocketErrorPayload classifies gqlgen's private frame structs through
// their exported data fields, without encoding normal frames to read their type.
func GraphQLSocketErrorPayload(value any) (kind, id string, payload json.RawMessage, err error) {
	frame := reflect.Indirect(reflect.ValueOf(value))
	if frame.Kind() != reflect.Struct {
		return "", "", nil, nil
	}
	kind = frame.FieldByName("Type").String()
	if kind != "error" && kind != "connection_error" {
		return "", "", nil, nil
	}
	body, operationID := frame.FieldByName("Payload"), frame.FieldByName("ID")
	if !body.IsValid() || body.Type() != reflect.TypeFor[json.RawMessage]() || operationID.Kind() != reflect.String {
		return "", "", nil, errors.New("invalid gqlgen WebSocket error frame")
	}
	return kind, operationID.String(), body.Bytes(), nil
}

type graphQLFailure struct {
	id         uuid.UUID
	code, path string
	next       *graphQLFailure
}

func (e *graphQLFailure) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	enc.AddString("errorId", e.id.String())
	enc.AddString("code", e.code)
	if e.path != "" {
		enc.AddString("path", e.path)
	}
	return nil
}

type graphQLFailures []*graphQLFailure

func (failures graphQLFailures) MarshalLogArray(enc zapcore.ArrayEncoder) error {
	for _, e := range failures {
		if err := enc.AppendObject(e); err != nil {
			return err
		}
	}
	return nil
}

func GraphQLError(ctx context.Context, code, path string) uuid.UUID {
	state, ok := ctx.Value(requestKey{}).(*request)
	if !ok {
		return uuid.New()
	}
	var id uuid.UUID
	if !state.graphqlError.Swap(true) && state.writer.status == 0 {
		id = state.writer.fail(code)
	} else {
		id = uuid.New()
	}
	if state.writer.status != http.StatusSwitchingProtocols {
		failure := &graphQLFailure{id: id, code: code, path: path}
		// Independent GraphQL fields can fail in parallel.
		for {
			failure.next = state.graphqlErrors.Load()
			if state.graphqlErrors.CompareAndSwap(failure.next, failure) {
				break
			}
		}
	}
	return id
}

func GraphQLResponse(ctx context.Context, firstError uuid.UUID) {
	if state, ok := ctx.Value(requestKey{}).(*request); ok && state.writer.status == 0 && firstError != uuid.Nil {
		state.writer.failureID = firstError
		state.writer.Header().Set(ErrorHeader, firstError.String())
	}
}

func ErrorID(w http.ResponseWriter, code string) uuid.UUID {
	for writer := w; ; {
		if response, ok := writer.(*response); ok {
			return response.fail(code)
		}
		nested, ok := writer.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			id := uuid.New()
			w.Header().Set(ErrorHeader, id.String())
			return id
		}
		writer = nested.Unwrap()
	}
}

type response struct {
	http.ResponseWriter
	status    int
	failureID uuid.UUID
	code      string
}

func (w *response) fail(code string) uuid.UUID {
	if w.failureID == uuid.Nil {
		w.failureID = uuid.New()
		w.Header().Set(ErrorHeader, w.failureID.String())
	}
	w.code = code
	return w.failureID
}

func (w *response) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	if status == http.StatusSwitchingProtocols || status >= 200 {
		if status >= 400 && w.failureID == uuid.Nil {
			w.fail("HTTP_" + strconv.Itoa(status))
		}
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *response) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *response) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *response) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *response) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err == nil && w.status == 0 {
		w.status = http.StatusOK
	}
	return err
}
