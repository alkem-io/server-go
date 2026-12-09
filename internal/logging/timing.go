package logging

import (
	"context"
	"regexp"
	"slices"
	"sync/atomic"
	"time"

	"go.uber.org/zap/zapcore"
)

type StatementTiming struct {
	Name, Preparation string
	Prepare, Execute  time.Duration
	Rows              int64
}

type RequestTiming struct {
	events      atomic.Pointer[timingEvent]
	resolve     timingSpan
	envelopeEnd time.Time
}

type timingSpan struct{ start, end time.Time }

type timingEvent struct {
	timingSpan
	kind      string
	statement StatementTiming
	next      *timingEvent
}

func TimingFrom(ctx context.Context) *RequestTiming {
	if state, ok := ctx.Value(requestKey{}).(*request); ok {
		return state.timing
	}
	return nil
}

func (t *RequestTiming) record(event *timingEvent) {
	for {
		event.next = t.events.Load()
		if t.events.CompareAndSwap(event.next, event) {
			return
		}
	}
}

func (t *RequestTiming) Acquire(start, end time.Time) {
	t.record(&timingEvent{kind: "acquire", timingSpan: timingSpan{start, end}})
}

func (t *RequestTiming) Query(start, end time.Time, statement StatementTiming) {
	t.record(&timingEvent{timingSpan: timingSpan{start, end}, statement: statement})
}

func (t *RequestTiming) Batch(start, end time.Time) {
	t.record(&timingEvent{kind: "batch", timingSpan: timingSpan{start, end}})
}

func (t *RequestTiming) Payload(start time.Time) {
	t.record(&timingEvent{kind: "payload", timingSpan: timingSpan{start, time.Now()}})
}

func (t *RequestTiming) Resolve(start time.Time) {
	t.resolve = timingSpan{start, time.Now()}
}

func (t *RequestTiming) Envelope() {
	if !t.resolve.end.IsZero() && t.envelopeEnd.IsZero() {
		t.envelopeEnd = time.Now()
	}
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func (t *RequestTiming) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	var acquire, batch, payload time.Duration
	var excluded []timingSpan
	var statements statementsField
	for e := t.events.Load(); e != nil; e = e.next {
		switch e.kind {
		case "acquire":
			acquire += e.end.Sub(e.start)
		case "batch":
			batch += e.end.Sub(e.start)
		case "payload":
			payload += e.end.Sub(e.start)
		default:
			statements = append(statements, e.statement)
			if e.statement.Preparation == "batch" {
				continue
			}
		}
		excluded = append(excluded, e.timingSpan)
	}
	slices.Reverse(statements)
	enc.AddFloat64("poolAcquireMs", ms(acquire))
	enc.AddFloat64("batchMs", ms(batch))
	if !t.resolve.start.IsZero() {
		enc.AddFloat64("graphqlExecutionMs", ms(t.resolve.end.Sub(t.resolve.start)))
		enc.AddFloat64("resolverGoMs", ms(resolverWall(t.resolve, excluded)))
		envelope := time.Duration(0)
		if !t.envelopeEnd.IsZero() {
			envelope = t.envelopeEnd.Sub(t.resolve.end)
		}
		enc.AddFloat64("responseEncodingMs", ms(payload+envelope))
	}
	return enc.AddArray("statements", statements)
}

// Exclude the union of database and payload spans even when GraphQL fields run concurrently.
func resolverWall(resolve timingSpan, excluded []timingSpan) time.Duration {
	slices.SortFunc(excluded, func(a, b timingSpan) int { return a.start.Compare(b.start) })
	at, remaining := resolve.start, resolve.end.Sub(resolve.start)
	for _, span := range excluded {
		from, until := span.start, span.end
		if from.Before(at) {
			from = at
		}
		if until.After(resolve.end) {
			until = resolve.end
		}
		if until.After(from) {
			remaining -= until.Sub(from)
			at = until
		}
	}
	return remaining
}

type statementsField []StatementTiming

var timingStatementName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,95}$`)

func (s statementsField) MarshalLogArray(enc zapcore.ArrayEncoder) error {
	for _, stmt := range s {
		if err := enc.AppendObject(stmt); err != nil {
			return err
		}
	}
	return nil
}

func (stmt StatementTiming) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	name, preparation := stmt.Name, stmt.Preparation
	if !timingStatementName.MatchString(name) {
		name = "unnamed"
	}
	if !slices.Contains([]string{"first_use", "cached_statement", "batch"}, preparation) {
		preparation = "not_observed"
	}
	enc.AddString("name", name)
	enc.AddString("preparation", preparation)
	enc.AddFloat64("prepareMs", ms(stmt.Prepare))
	enc.AddFloat64("executeMs", ms(stmt.Execute))
	enc.AddInt64("rows", stmt.Rows)
	return nil
}
