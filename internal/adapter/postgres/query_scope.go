package postgres

import (
	"context"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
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

// keysetRounds runs a store's list rounds under app.CollectPage, the one round rule (alkem-io/server-go#237): the first
// span is first (the page and its next-page row), each next one twice the last, until round reports the page full or
// reads fewer candidates than its span. round keeps the scan position and the passing rows inside the store's bound read;
// only passing rows leave the store, and the caller's public cursor is the last row it serves.
func keysetRounds(ctx context.Context, first int32, round func(ctx context.Context, span int32) (read int, full bool, err error)) error {
	// a store's first counts the next-page row; a store asked for one row reads a span of two
	_, _, err := app.CollectPage(ctx, max(int(first)-1, 1), func(ctx context.Context, span int) (app.RoundRead[struct{}], error) {
		read, full, err := round(ctx, int32(span)) //nolint:gosec // spans start at a clamped page size
		return app.RoundRead[struct{}]{Read: read, Done: full}, err
	})
	return err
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
