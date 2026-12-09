package postgres

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/logging"
)

// SQLTracer counts queries and accumulates DB time into the request-scoped
// app.SQLStats collector. When no collector is in the context
// (non-dev mode, background work) it leaves those counters untouched. The
// same hooks collect optional request timing for Core. Attach via ConnConfig.Tracer.
type SQLTracer struct{ requestTiming bool }

type timingTracer struct{ SQLTracer }

func QueryTracer(requestTiming bool) pgx.QueryTracer {
	if requestTiming {
		return timingTracer{SQLTracer{requestTiming: true}}
	}
	return SQLTracer{}
}

type queryStartKey struct{}
type batchStartKey struct{}
type batchStart struct {
	at   time.Time
	span trace.Span
}
type acquireStartKey struct{}

type queryStart struct {
	at, prepareAt     time.Time
	name, preparation string
	control           bool
	prepare           time.Duration
	timing            *logging.RequestTiming
	span              trace.Span
}

func IsTransactionControl(statement string) bool {
	for field := range strings.FieldsSeq(statement) {
		keyword := strings.TrimSuffix(field, ";")
		return strings.EqualFold(keyword, "BEGIN") || strings.EqualFold(keyword, "COMMIT") || strings.EqualFold(keyword, "ROLLBACK")
	}
	return false
}

func (s SQLTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	start := &queryStart{
		at: time.Now(), control: IsTransactionControl(data.SQL), name: pgscope.StatementName(data.SQL), timing: s.timing(ctx),
	}
	// A prepare callback overrides this default for a first-use statement.
	if start.timing != nil && len(data.Args) > 0 && conn.Config().DefaultQueryExecMode == pgx.QueryExecModeCacheStatement {
		start.preparation = "cached_statement"
	}
	ctx, start.span = logging.SQLSpan(ctx, start.name)
	return context.WithValue(ctx, queryStartKey{}, start)
}

func (s SQLTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	start := ctx.Value(queryStartKey{}).(*queryStart)
	logging.EndSQLSpan(start.span, data.Err)
	stats := app.SQLStatsFrom(ctx)
	if stats == nil && !s.requestTiming && data.Err == nil {
		return
	}
	end := time.Now()
	elapsed := end.Sub(start.at)
	if start.timing != nil {
		start.timing.Query(start.at, end, logging.StatementTiming{
			Name: start.name, Preparation: start.preparation, Prepare: start.prepare,
			Execute: max(0, elapsed-start.prepare), Rows: data.CommandTag.RowsAffected(),
		})
	}
	finishQuery(ctx, stats, start.name, start.control, elapsed, data.Err)
}

// TraceBatchStart starts the wall clock for the entire batch.
func (SQLTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	ctx, span := logging.SQLSpan(ctx, "batch")
	return context.WithValue(ctx, batchStartKey{}, batchStart{time.Now(), span})
}

func (s SQLTracer) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	stats, timing := app.SQLStatsFrom(ctx), s.timing(ctx)
	var name string
	if timing != nil || data.Err != nil {
		name = pgscope.StatementName(data.SQL)
	}
	if timing != nil {
		end, start := time.Now(), data.ReadStartTime
		if start.IsZero() {
			start = end
		}
		timing.Query(start, end, logging.StatementTiming{
			Name: name, Preparation: "batch", Execute: end.Sub(start), Rows: data.CommandTag.RowsAffected(),
		})
	}
	finishQuery(ctx, stats, name, stats != nil && IsTransactionControl(data.SQL), 0, data.Err)
}

func (s SQLTracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData) {
	batch := ctx.Value(batchStartKey{}).(batchStart)
	logging.EndSQLSpan(batch.span, data.Err)
	stats, timing := app.SQLStatsFrom(ctx), s.timing(ctx)
	if stats == nil && timing == nil {
		return
	}
	start, end := batch.at, time.Now()
	if timing != nil {
		timing.Batch(start, end)
	}
	if stats != nil {
		stats.AddTime(end.Sub(start))
	}
}

func (s SQLTracer) timing(ctx context.Context) *logging.RequestTiming {
	if s.requestTiming {
		return logging.TimingFrom(ctx)
	}
	return nil
}

func finishQuery(ctx context.Context, stats *app.SQLStats, name string, control bool, elapsed time.Duration, err error) {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "AKZ01" {
		app.RequestLogger(ctx).Error("SQL viewer identity missing", zap.String("query", name), zap.Error(err))
	}
	if stats != nil {
		if control {
			stats.RecordControl(elapsed)
		} else {
			stats.Record(elapsed)
		}
	}
}

func (timingTracer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	if logging.TimingFrom(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, acquireStartKey{}, time.Now())
}

func (timingTracer) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireEndData) {
	if start, ok := ctx.Value(acquireStartKey{}).(time.Time); ok {
		logging.TimingFrom(ctx).Acquire(start, time.Now())
	}
}

func (timingTracer) TracePrepareStart(ctx context.Context, _ *pgx.Conn, _ pgx.TracePrepareStartData) context.Context {
	if start, _ := ctx.Value(queryStartKey{}).(*queryStart); start != nil && start.timing != nil {
		start.prepareAt = time.Now()
	}
	return ctx
}

func (timingTracer) TracePrepareEnd(ctx context.Context, _ *pgx.Conn, data pgx.TracePrepareEndData) {
	if start, _ := ctx.Value(queryStartKey{}).(*queryStart); start != nil && !start.prepareAt.IsZero() {
		start.preparation = "cached_statement"
		if !data.AlreadyPrepared {
			start.prepare += time.Since(start.prepareAt)
			start.preparation = "first_use"
		}
		start.prepareAt = time.Time{}
	}
}
