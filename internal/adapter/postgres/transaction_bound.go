package postgres

import (
	"context"
	"time"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
)

func (s *Store) inTx(ctx context.Context, source interface {
	Write(context.Context, time.Duration, func(context.Context, *pgscope.View) error) error
}, fn func(context.Context, *pgscope.View) error) error {
	if s.view != nil {
		return s.view.Use(ctx, fn)
	}
	return source.Write(ctx, s.transactionBound, fn)
}
