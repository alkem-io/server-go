package scope

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alkem-io/server-go/internal/app"
)

type binding struct {
	identity app.ActingIdentity
	failure  error
}
type transaction struct {
	tx          pgx.Tx
	operation   *operationRead
	deadline    time.Time
	binding     *binding
	closed      bool
	afterCommit []func(context.Context)
}

func run(ctx context.Context, source interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}, bound time.Duration, options pgx.TxOptions, fn func(context.Context, *transaction) error) error {
	if err := checkAcquisition(ctx, "transaction"); err != nil {
		return err
	}
	var deadline time.Time
	if bound > 0 {
		deadline = time.Now().Add(bound)
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	tx, err := source.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	held := &transaction{tx: tx, deadline: deadline, binding: &binding{}}
	defer held.rollback(ctx)
	defer func() { held.closed = true }()
	callbackErr := fn(context.WithValue(ctx, transactionContextKey{}, true), held)
	if held.binding.failure != nil {
		return errors.Join(callbackErr, held.binding.failure)
	}
	if callbackErr != nil {
		return callbackErr
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	held.closed = true
	for _, callback := range held.afterCommit {
		callback(ctx)
	}
	return nil
}

// rollback outlives a cancelled request but not the transaction's own deadline, DB_TRANSACTION_TIMEOUT (the operator's
// measured bound): the server ends the session at that bound anyway (transaction_timeout), and a rollback that fails
// there makes pgx close the connection, so a stalled backend holds neither the connection nor the caller past it.
func (t *transaction) rollback(ctx context.Context) {
	ctx, cancel := t.context(context.WithoutCancel(ctx))
	defer cancel()
	_ = t.tx.Rollback(ctx)
}
func (t *transaction) context(ctx context.Context) (context.Context, context.CancelFunc) {
	if t.deadline.IsZero() {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, t.deadline)
}
func (t *transaction) exec(ctx context.Context, statement string, args ...any) (pgconn.CommandTag, error) {
	if t.operation != nil {
		rows, err := t.query(ctx, statement, args...)
		if err != nil {
			return pgconn.CommandTag{}, err
		}
		rows.Close()
		return rows.CommandTag(), rows.Err()
	}
	ctx, cancel := t.context(ctx)
	defer cancel()
	return t.tx.Exec(ctx, statement, args...)
}
func (t *transaction) query(ctx context.Context, statement string, args ...any) (pgx.Rows, error) {
	ctx, cancel := t.context(ctx)
	if t.operation != nil {
		return t.operation.query(ctx, cancel, statement, args)
	}
	rows, err := t.tx.Query(ctx, statement, args...)
	if err != nil {
		cancel()
		return nil, err
	}
	return &boundedRows{Rows: rows, cancel: cancel}, nil
}
func (t *transaction) queryRow(ctx context.Context, statement string, args ...any) pgx.Row {
	if t.operation != nil {
		rows, err := t.query(ctx, statement, args...)
		if err != nil {
			return refusedRow{err}
		}
		return operationRow{rows}
	}
	ctx, cancel := t.context(ctx)
	return &boundedRow{Row: t.tx.QueryRow(ctx, statement, args...), cancel: cancel}
}

type boundedRows struct {
	pgx.Rows
	cancel  context.CancelFunc
	release func() error
	err     error
}

// pgx v5.13 input/output capability audit (redo on upgrade):
//   - View forwards query inputs; pgx passes its connection to any QueryRewriter.
//     Repository callers supply positional values.
//   - QueryExecMode, QueryResultFormats and QueryResultFormatsByOID inputs:
//     data-only options; positional values/codec callbacks receive no SQL handle.
//   - Rows.Next, Values, RawValues, FieldDescriptions, TypeMap, CommandTag and Err:
//     data/cursor/codec access only; no connection or transaction handle.
//   - Rows.Close: closes the cursor and cancels its bounded context.
//   - Rows.Conn: suppressed; Rows.Scan and Row.Scan: wrap RowScanner destinations.
//   - RowScanner.ScanRow: receives the same Conn-suppressed rows facade; pgx still
//     performs scanning and fatal-error handling.
//   - Exec's CommandTag: private string with data-only methods; Use,
//     WithSavepoint returns an error, never lifecycle/batch handles.
func (r *boundedRows) Close() {
	r.Rows.Close()
	if r.release != nil {
		r.err = r.release()
		r.release = nil
	}
	r.cancel()
}
func (r *boundedRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	r.Close()
	return false
}
func (r *boundedRows) Err() error             { return errors.Join(r.Rows.Err(), r.err) }
func (*boundedRows) Conn() *pgx.Conn          { return nil }
func (r *boundedRows) Scan(dest ...any) error { return r.Rows.Scan(resultDestinations(dest)...) }

func resultDestinations(dest []any) []any {
	if len(dest) == 1 {
		if scanner, ok := dest[0].(pgx.RowScanner); ok {
			return []any{boundedScanner{scanner}}
		}
	}
	return dest
}

type boundedScanner struct{ pgx.RowScanner }

func (s boundedScanner) ScanRow(rows pgx.Rows) error {
	return s.RowScanner.ScanRow(&boundedRows{Rows: rows, cancel: func() {}})
}

type boundedRow struct {
	pgx.Row
	cancel context.CancelFunc
}

type operationRow struct{ rows pgx.Rows }

func (r operationRow) Scan(dest ...any) error {
	_, err := pgx.CollectOneRow(r.rows, func(row pgx.CollectableRow) (struct{}, error) {
		return struct{}{}, row.Scan(dest...)
	})
	return err
}

func (r *boundedRow) Scan(dest ...any) error {
	defer r.cancel()
	return r.Row.Scan(resultDestinations(dest)...)
}
