package scope

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alkem-io/server-go/internal/app"
)

type poolQueries struct{ pool *pgxpool.Pool }

func (q poolQueries) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := checkAcquisition(ctx, StatementName(sql)); err != nil {
		return pgconn.CommandTag{}, err
	}
	return q.pool.Exec(ctx, sql, args...)
}
func (q poolQueries) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if err := checkAcquisition(ctx, StatementName(sql)); err != nil {
		return nil, err
	}
	if op, _ := ctx.Value(operationReadKey{}).(*operationRead); op != nil && op.source.pool == q.pool {
		return (&View{held: &op.held}).Query(ctx, sql, args...)
	}
	return q.pool.Query(ctx, sql, args...)
}
func (q poolQueries) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := checkAcquisition(ctx, StatementName(sql)); err != nil {
		return refusedRow{err}
	}
	if op, _ := ctx.Value(operationReadKey{}).(*operationRead); op != nil && op.source.pool == q.pool {
		return (&View{held: &op.held}).QueryRow(ctx, sql, args...)
	}
	return q.pool.QueryRow(ctx, sql, args...)
}

// The first statement can enter through a View. Only its owning operation can acquire the connection at that point.
func (q poolQueries) acquireOperation(ctx context.Context, op *operationRead) error {
	if active, _ := ctx.Value(operationReadKey{}).(*operationRead); active != op || q.pool != op.source.pool {
		return app.ErrActorUnbound
	}
	conn, err := q.pool.Acquire(ctx)
	if err == nil {
		op.conn = conn
	}
	return err
}

type refusedRow struct{ err error }

func (r refusedRow) Scan(...any) error { return r.err }

func StatementName(sql string) string {
	prefix := [...]string{"--", "name:"}
	i := 0
	for field := range strings.FieldsSeq(sql) {
		if i == len(prefix) {
			return field
		}
		if field != prefix[i] {
			break
		}
		i++
	}
	return "raw SQL"
}

// SendBatch is the guarded executor of a batch (FileOccurrence): name is the statement it serves.
func (q poolQueries) SendBatch(ctx context.Context, batch *pgx.Batch, name string) (pgx.BatchResults, error) {
	if err := checkAcquisition(ctx, name); err != nil {
		return nil, err
	}
	return q.pool.SendBatch(ctx, batch), nil
}
