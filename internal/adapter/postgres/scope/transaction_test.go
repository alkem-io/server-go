package scope

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// A request cancelled while its transaction is open still has the transaction rolled back, and a backend that never
// answers the rollback holds it only until the transaction's own deadline (DB_TRANSACTION_TIMEOUT), not longer.
func TestRollbackOnAStalledBackendEndsAtTheTransactionBound(t *testing.T) {
	const bound = 300 * time.Millisecond
	backend := &stalledBackend{}
	request, cancel := context.WithCancel(t.Context())
	defer cancel()
	abandoned := errors.New("request abandoned")
	var deadline time.Time
	err := run(request, backend, bound, pgx.TxOptions{}, func(_ context.Context, held *transaction) error {
		deadline = held.deadline
		cancel()
		return abandoned
	})
	require.ErrorIs(t, err, abandoned)
	require.Equal(t, deadline, backend.deadline, "the rollback runs under the transaction's own deadline")
	require.ErrorIs(t, backend.ended, context.DeadlineExceeded, "the bound, not the request's cancellation, ended the rollback")
	require.WithinDuration(t, deadline, time.Now(), bound, "the stalled rollback returned at the bound")
}

// stalledBackend is a connection whose backend never answers its rollback.
type stalledBackend struct {
	pgx.Tx
	deadline time.Time
	ended    error
}

func (b *stalledBackend) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) { return b, nil }

func (b *stalledBackend) Rollback(ctx context.Context) error {
	b.deadline, _ = ctx.Deadline()
	select {
	case <-ctx.Done():
		b.ended = ctx.Err()
	case <-time.After(5 * time.Second):
		b.ended = errors.New("the rollback outlived its bound")
	}
	return b.ended
}
