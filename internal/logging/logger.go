package logging

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type Settings struct {
	Level         zapcore.Level
	Format        string
	AccessLog     bool
	RequestTiming bool
}

type InvalidSetting string

func (e InvalidSetting) Error() string { return string(e) + " is invalid" }

// DiscardStandardLogs keeps raw HTTP and transport errors, including client addresses, out of service logs.
func DiscardStandardLogs() { log.SetOutput(io.Discard) }

func New(output io.Writer, service string, settings Settings) *zap.Logger {
	encoding := zapcore.EncoderConfig{
		TimeKey: "timestamp", LevelKey: "level", MessageKey: "message", NameKey: "context",
		EncodeLevel: zapcore.LowercaseLevelEncoder, EncodeName: zapcore.FullNameEncoder,
		EncodeTime: func(t time.Time, a zapcore.PrimitiveArrayEncoder) {
			a.AppendString(t.UTC().Format("2006-01-02T15:04:05.000Z"))
		},
	}
	encoder := zapcore.NewJSONEncoder(encoding)
	if settings.Format == "console" {
		encoder = zapcore.NewConsoleEncoder(encoding)
	}
	core := zapcore.NewCore(encoder, zapcore.Lock(zapcore.AddSync(output)), zap.DebugLevel).
		With([]zap.Field{zap.String("label", "alkemio-server"), zap.String("service", service)})
	return zap.New(safeCore{Core: core, service: service, level: settings.Level, accessLog: settings.AccessLog, requestTiming: settings.RequestTiming})
}

type safeCore struct {
	zapcore.Core
	service       string
	level         zapcore.Level
	accessLog     bool
	requestTiming bool
}

func (c safeCore) Enabled(level zapcore.Level) bool { return level >= c.level }

func accessLogger(logger *zap.Logger) *zap.Logger {
	return logger.Named("requests").WithOptions(zap.WrapCore(func(core zapcore.Core) zapcore.Core {
		if c, ok := core.(safeCore); ok && c.accessLog {
			c.level = zap.InfoLevel
			return c
		}
		return core
	}))
}

func (c safeCore) With(fields []zap.Field) zapcore.Core {
	c.Core = c.Core.With(safeFields(fields))
	return c
}

func (c safeCore) Check(entry zapcore.Entry, checked *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(entry.Level) {
		return checked.AddCore(entry, c)
	}
	return checked
}

func (c safeCore) Write(entry zapcore.Entry, fields []zap.Field) error {
	name := entry.LoggerName[strings.LastIndexByte(entry.LoggerName, '.')+1:]
	switch name {
	case "requests", "nest-filter", "auth", "activity", "notifications", "collaboration", "file-manager":
	case "ws", "rooms", "preview", "nats":
		name = "collaboration"
	default:
		name = "not_specified"
	}
	if name == "not_specified" && c.service == "file" {
		name = "file-manager"
	} else if name == "not_specified" && c.service == "collaboration" {
		name = "collaboration"
	}
	entry.LoggerName = name
	fields = safeFields(fields)
	switch entry.Message {
	case "request completed", "request failed", "graphql request failed", "graphql mutation started":
		if message := requestMessage(entry.Message, fields); message != "" {
			fields = append(fields, zap.String("event", entry.Message))
			entry.Message = message
		}
	}
	return c.Core.Write(entry, fields)
}

type requestLogDetails struct {
	method, route, operation, kind, roots, resolver, phase, code, rule, reason, detail, outcome string
	status                                                                                      int
	elapsed                                                                                     string
}

func requestMessage(event string, fields []zap.Field) string {
	var details requestLogDetails
	var failures graphQLFailures
	for _, field := range fields {
		details.read(field)
		if field.Key == "graphqlErrors" {
			failures, _ = field.Interface.(graphQLFailures)
		}
	}
	start := strings.TrimSpace(details.method + " " + details.route)
	if details.kind != "" {
		if details.operation == "" {
			details.operation, details.roots = details.roots, ""
		}
		start += " " + strings.TrimSpace(details.kind+" "+details.operation)
	}
	if field := cmp.Or(details.resolver, details.roots); field != "" {
		start += " [" + field + "]"
	}
	if start = strings.TrimSpace(start); start == "" {
		return ""
	}
	if event == "graphql mutation started" {
		return start + " started"
	}
	message := start + " → " + details.result() + details.elapsed
	for _, cause := range []string{details.rule, details.reason, details.detail} {
		if cause != "" {
			message += " · " + cause
		}
	}
	if len(failures) != 0 {
		message += failures.summary()
	}
	return message
}

func (d *requestLogDetails) result() string {
	result := strings.TrimSpace(d.phase + " " + d.code)
	if d.status != 0 {
		status := strconv.Itoa(d.status)
		if d.code == "HTTP_"+status {
			result = http.StatusText(d.status)
		}
		result = strings.TrimSpace(status + " " + result)
	}
	if d.outcome == "aborted" || d.outcome == "error" && d.status < 400 && d.code == "" {
		result = strings.TrimSpace(result + " " + d.outcome)
	}
	return result
}

func (failures graphQLFailures) summary() string {
	var out strings.Builder
	fmt.Fprintf(&out, " · GraphQL errors=%d", len(failures))
	for _, e := range failures {
		fmt.Fprintf(&out, " · %s %s (%s)", cmp.Or(e.path, "operation"), e.code, e.id)
	}
	return out.String()
}

func (d *requestLogDetails) read(field zap.Field) {
	switch field.Key {
	case "method":
		d.method = field.String
	case "route":
		d.route = field.String
	case "operationName":
		d.operation = field.String
	case "operationType":
		d.kind = field.String
	case "operationFields":
		d.roots = field.String
	case "resolverField":
		d.resolver = field.String
	case "phase":
		d.phase = field.String
	case "status":
		d.status = int(field.Integer)
	case "elapsed":
		d.elapsed = elapsedMessage(field.Integer)
	case "code":
		d.code = field.String
	case "outcome":
		d.outcome = field.String
	case "validationRule":
		d.rule = field.String
	case "reason":
		d.reason = field.String
	case "errorMessage":
		d.detail = field.String
	}
}

func elapsedMessage(bits int64) string {
	if bits >= 0 {
		return fmt.Sprintf(" in %.1f ms", math.Float64frombits(uint64(bits)))
	}
	return ""
}

var sqlstate = regexp.MustCompile(`^[A-Z0-9]{5}$`)

func safeFields(fields []zap.Field) []zap.Field {
	var safe []zap.Field
	for _, field := range fields {
		var allowed bool
		switch field.Type {
		case zapcore.ErrorType:
			safe = appendErrorFields(safe, field.Interface)
		case zapcore.ObjectMarshalerType:
			_, timing := field.Interface.(*RequestTiming)
			allowed = timing && field.Key == "timing"
		case zapcore.ArrayMarshalerType:
			_, failures := field.Interface.(graphQLFailures)
			allowed = failures && field.Key == "graphqlErrors"
		case zapcore.StringerType:
			field, allowed = safeIDField(field)
		case zapcore.StringType:
			allowed = safeStringField(field)
		case zapcore.Uint64Type:
			allowed = field.Key == "streamSequence"
		case zapcore.Int64Type, zapcore.Int32Type, zapcore.Float64Type, zapcore.BoolType:
			switch field.Key {
			case "line", "column", "status", "elapsed", "errorCount", "outboxID", "attempt", "count", "panic", "size", "sent":
				allowed = true
			}
		}
		if allowed {
			safe = append(safe, field)
		}
	}
	return safe
}

func appendErrorFields(fields []zap.Field, value any) []zap.Field {
	if diagnostic, ok := value.(diagnosticError); ok {
		value = diagnostic.cause
		if message := diagnostic.Error(); message != "" {
			fields = append(fields, zap.String("errorMessage", message))
		}
		if recovered, ok := errors.AsType[panicDiagnostic](diagnostic.cause); ok {
			fields = append(fields, zap.Bool("panic", true), zap.String("stack", recovered.stack))
		}
		for annotated, ok := value.(diagnosedError); ok; annotated, ok = value.(diagnosedError) {
			value = annotated.cause
		}
	}
	fields = append(fields, zap.String("exceptionName", fmt.Sprintf("%T", value)))
	var setting InvalidSetting
	if err, ok := value.(error); ok && errors.As(err, &setting) {
		fields = append(fields, zap.String("setting", string(setting)))
	}
	return fields
}

func safeIDField(field zap.Field) (zap.Field, bool) {
	id, ok := field.Interface.(uuid.UUID)
	if !ok || id == uuid.Nil {
		return field, false
	}
	if field.Key == "actorID" {
		field.Key = "actorId"
	}
	switch field.Key {
	case "requestId", "httpRequestId", "correlationId", "entityId", "errorId", "actorId", "invocationId",
		"requesterID", "recipientID", "document_id", "file_id":
		return field, true
	default:
		return field, false
	}
}

func safeStringField(field zap.Field) bool {
	switch field.Key {
	case "action", "route", "method", "outcome", "code", "kind", "capability", "query", "marker", "site", "exceptionName",
		"fanout", "metadata_store", "checkpoint_store", "auth_mode", "authz_mode":
		return true
	case "operationName", "validationRule", "resolverField":
		return field.String != "" && len(field.String) <= 128
	case "operationFields", "queryShape":
		return field.String != "" && len(field.String) <= 512
	case "trace_id":
		return traceID.MatchString(field.String)
	case "sqlstate":
		return sqlstate.MatchString(field.String)
	case "operationType":
		return slices.Contains([]string{"query", "mutation", "subscription"}, field.String)
	case "phase":
		return slices.Contains([]string{"transport", "parse", "validation", "execution"}, field.String)
	case "reason":
		return slices.Contains([]string{
			"provider_error", "state_mismatch", "code_missing", "exchange", "nonce_mismatch",
			"token_exchange_failed", "session_establish_failed", "handoff_store_failed",
			"handoff_store_unavailable", "code_unknown_or_expired", "verifier_missing", "verifier_mismatch",
			"empty", "too-long", "control-char", "has-scheme", "not-absolute-path", "protocol-relative",
			"request_json_invalid", "request_body_unreadable", "variables_json_invalid", "extensions_json_invalid",
			"unsupported_transport", "get_requires_query", "vc_capture_limit",
		}, field.String)
	case "limit":
		return slices.Contains([]string{"candidate_budget", "per_parent_posts", "text_bytes"}, field.String)
	default:
		return false
	}
}
