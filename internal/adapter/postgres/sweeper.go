package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"

	"github.com/alkem-io/server-go/internal/app"
)

type Sweeper struct {
	store  *Store
	logger *zap.Logger
}

func NewSweeper(store *Store, logger *zap.Logger) *Sweeper {
	return &Sweeper{store: store, logger: logger}
}

// EnsurePartitions blocks on concurrent maintenance before startup opens ingress.
// Each call is its own transaction; a busy sweeper is never mistaken for readiness.
func (s *Sweeper) EnsurePartitions(ctx context.Context) error {
	q := unboundQueries(s.store.source)
	if err := q.SweepActivityPartitions(ctx); err != nil {
		return fmt.Errorf("prepare activity partitions: %w", err)
	}
	if err := q.SweepNotificationPartitions(ctx); err != nil {
		return fmt.Errorf("prepare notification partitions: %w", err)
	}
	return nil
}

// Run executes each maintenance job in its own transaction.
// Deferred partition jobs return ErrPartitionMaintenanceDeferred after the other
// jobs finish; the next tick retries them.
func (s *Sweeper) Run(ctx context.Context) error {
	jobs := []struct {
		name string
		run  func(context.Context, *BoundStore) error
	}{
		{"sweeper:activity-partitions", func(ctx context.Context, b *BoundStore) error { return b.q.SweepActivityPartitions(ctx) }},
		{"sweeper:notification-partitions", func(ctx context.Context, b *BoundStore) error { return b.q.SweepNotificationPartitions(ctx) }},
	}
	var deferred error
	for _, job := range jobs {
		err := s.store.source.Write(ctx, s.store.transactionBound, func(ctx context.Context, tx *pgscope.View) error {
			bound := s.store.BindView(tx)
			if _, err := bound.db.Exec(ctx, "SET LOCAL lock_timeout = '200ms'"); err != nil {
				return err
			}
			return job.run(ctx, bound)
		})
		var lockError *pgconn.PgError
		if errors.As(err, &lockError) && lockError.Code == "55P03" {
			s.logger.Warn("partition maintenance deferred", zap.String("job", job.name), zap.Error(err))
			deferred = errors.Join(deferred, fmt.Errorf("%s: %w", job.name, app.ErrPartitionMaintenanceDeferred))
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %w", job.name, mapErr(err))
		}
	}
	return deferred
}
