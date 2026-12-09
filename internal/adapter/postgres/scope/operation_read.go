package scope

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type operationReadKey struct{}

type operationRead struct {
	source *Source
	held   transaction

	// Fields under the same root may run concurrently. Dispatch on one connection in turn.
	mu   sync.Mutex
	conn *pgxpool.Conn
	done bool
}

func (s *Source) QueryOperation(ctx context.Context, bound time.Duration, read func(context.Context) error) (err error) {
	if err := checkAcquisition(ctx, "operation read"); err != nil {
		return err
	}
	if ctx.Value(operationReadKey{}) != nil {
		return ErrNestedAcquisition
	}
	actor := app.ActorFrom(ctx)
	op := &operationRead{source: s}
	op.held = transaction{operation: op, binding: &binding{identity: app.ActingIdentity{Requester: actor.Requester, Effective: actor.Effective}}}
	if bound > 0 {
		op.held.deadline = time.Now().Add(bound)
	}
	defer func(ctx context.Context) { err = errors.Join(err, op.finish(ctx, err != nil)) }(ctx)
	return read(context.WithValue(ctx, operationReadKey{}, op))
}

func (op *operationRead) finish(ctx context.Context, failed bool) error {
	op.mu.Lock()
	defer op.mu.Unlock()
	op.done = true
	if op.conn == nil {
		return nil
	}
	defer op.conn.Release()
	if op.held.tx == nil {
		return nil // the only statement used an implicit transaction
	}
	defer rollback(ctx, op.held.tx)
	if failed {
		return nil
	}
	err := op.held.tx.Commit(ctx)
	if errors.Is(err, pgx.ErrTxCommitRollback) || errors.Is(err, pgx.ErrTxClosed) {
		return nil // the failing statement already reported its error to the resolver
	}
	return err
}

func (op *operationRead) query(ctx context.Context, cancel context.CancelFunc, statement string, args []any) (pgx.Rows, error) {
	op.mu.Lock()
	rows, batch, err := op.start(ctx, statement, args)
	if err != nil {
		op.mu.Unlock()
		cancel()
		return nil, err
	}
	return &boundedRows{Rows: rows, cancel: cancel, release: func() error {
		defer op.mu.Unlock()
		if batch != nil {
			return batch.Close()
		}
		return nil
	}}, nil
}

func (op *operationRead) start(ctx context.Context, statement string, args []any) (pgx.Rows, pgx.BatchResults, error) {
	if op.done || op.conn != nil && op.held.tx == nil {
		return nil, nil, app.ErrActorUnbound
	}
	if op.held.tx != nil {
		rows, err := op.held.tx.Query(ctx, statement, args...)
		return rows, nil, err
	}
	identity := op.held.binding.identity
	if err := CheckIdentity(ctx, identity); err != nil {
		return nil, nil, err
	}
	if err := (poolQueries{op.source.pool}).acquireOperation(ctx, op); err != nil {
		return nil, nil, err
	}
	if err := loadAuthorizationTypes(ctx, op.conn.Conn()); err != nil {
		return nil, nil, err
	}
	implicit, _ := ctx.Value(app.SingleStatementReadKey{}).(bool)
	batch := &pgx.Batch{}
	if !implicit {
		batch.BeginTx(pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	}
	batch.Queue(operationBindingSQL(implicit), identity.Effective, identity.Requester)
	batch.Queue(statement, args...)
	result := op.conn.SendBatch(ctx, batch)
	op.held.tx = result.Tx()
	if !implicit {
		if _, err := result.Exec(); err != nil {
			_ = result.Close()
			return nil, nil, err
		}
	}
	if _, err := result.Exec(); err != nil {
		_ = result.Close()
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "22012" {
			return nil, nil, domain.ErrForbidden
		}
		return nil, nil, err
	}
	rows, err := result.Query()
	if err != nil {
		_ = result.Close()
	}
	return rows, result, err
}

// The batch contains the dependent read already. Abort the transaction on a mismatched existing binding before PostgreSQL executes it.
func operationBindingSQL(implicit bool) string {
	s := "WITH identity AS MATERIALIZED (" + actorStatement(false) + ") SELECT 1 / count(*)::integer FROM identity"
	if implicit {
		s += ", set_config('transaction_read_only','on',true)"
	}
	return s
}
