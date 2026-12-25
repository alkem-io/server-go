package postgres

import (
	"context"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
)

// unboundQueries exposes the opaque, explicitly non-verdict capability only.
func unboundQueries(source interface{ Unbound() pgscope.Unbound }) pgscope.Unbound {
	return source.Unbound()
}

func readValue[T any](ctx context.Context, s *Store, read func(context.Context, *BoundStore) (T, error)) (T, error) {
	var value T
	err := s.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
		scoped := context.WithValue(ctx, readScopeKey{}, readScope{source: s.source, store: bound})
		return withStandingBatch(scoped, bound, func(ctx context.Context) (err error) {
			value, err = read(ctx, bound)
			return err
		})
	})
	return value, err
}

func writeOnly(ctx context.Context, s *Store, write func(context.Context, *BoundStore) error) error {
	return mapErr(s.inTx(ctx, s.source, func(ctx context.Context, tx *pgscope.View) error {
		return s.BindView(tx).writeAccessChanges(ctx, write)
	}))
}

func writeValue[T any](ctx context.Context, s *Store, write func(context.Context, *BoundStore) (T, error)) (T, error) {
	var value T
	err := writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		var err error
		value, err = write(ctx, bound)
		return err
	})
	return value, err
}
