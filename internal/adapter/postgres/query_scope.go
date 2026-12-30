package postgres

import (
	"context"
	"math"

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

// keysetRounds reads a list page in rounds: round reads at most span candidates from its cursor, the first span is the
// page's first+1 and each next one twice the last, until round reports the page full or reads fewer candidates than its
// span, so the database reads only the candidates the page needs (alkem-io/server-go#237). Each round runs on ctx, the
// bound callback's context.
func keysetRounds(ctx context.Context, first int32, round func(ctx context.Context, span int32) (read int, full bool, err error)) error {
	for span := first; ; span = min(span, math.MaxInt32/2) * 2 {
		read, full, err := round(ctx, span)
		if err != nil || full || read < int(span) {
			return err
		}
	}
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
