package scope

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// FileOccurrence decides one file occurrence in one round trip: the read-only flag, the actor bind and the check go as one
// batch under one Sync, one implicit transaction (the per-download verdict). Read-only keeps the
// evaluator on the statement-start clock and the read free of writes; set_config sets it without the WARNING that SET
// TRANSACTION raises outside a transaction block.
func (s *Source) FileOccurrence(ctx context.Context, arg sqlc.CheckFileOccurrenceAccessParams) (sqlc.CheckFileOccurrenceAccessRow, error) {
	return sqlc.New(oneRead{poolQueries{s.pool}, s.bound}).CheckFileOccurrenceAccess(ctx, arg)
}

type oneRead struct {
	q     poolQueries
	bound time.Duration
}

func (oneRead) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, domain.ErrInvalid
}
func (oneRead) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, domain.ErrInvalid
}
func (r oneRead) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	actor := app.ActorFrom(ctx)
	identity := app.ActingIdentity{Requester: actor.Requester, Effective: actor.Effective}
	if err := CheckIdentity(ctx, identity); err != nil {
		return refusedRow{err}
	}
	cancel := context.CancelFunc(func() {})
	if r.bound > 0 {
		ctx, cancel = context.WithTimeout(ctx, r.bound)
	}
	batch := &pgx.Batch{}
	batch.Queue(`SELECT set_config('transaction_read_only','on',true)`)
	batch.Queue(actorStatement(false), identity.Effective, identity.Requester)
	batch.Queue(sql, args...)
	results, err := r.q.SendBatch(ctx, batch, StatementName(sql))
	if err != nil {
		cancel()
		return refusedRow{err}
	}
	return oneRow{results: results, cancel: cancel}
}

type oneRow struct {
	results pgx.BatchResults
	cancel  context.CancelFunc
}

func (o oneRow) Scan(dest ...any) error {
	defer o.cancel()
	if err := scanOne(o.results, dest); err != nil {
		_ = o.results.Close()
		return err
	}
	return o.results.Close()
}

func scanOne(results pgx.BatchResults, dest []any) error {
	var tag pgconn.CommandTag
	for range 2 { // the read-only flag, then the actor bind
		var err error
		if tag, err = results.Exec(); err != nil {
			return err
		}
	}
	if tag.RowsAffected() != 1 {
		return domain.ErrForbidden
	}
	return results.QueryRow().Scan(dest...)
}
