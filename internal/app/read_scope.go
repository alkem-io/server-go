package app

import "context"

// SingleStatementReadKey marks a query root whose selection needs just one repository statement.
type SingleStatementReadKey struct{}

type ReadScope interface {
	WithReadScope(context.Context, func(context.Context) error) error
}

func readDocument[T any](ctx context.Context, scope ReadScope, read func(context.Context) (T, error)) (T, error) {
	var value T
	err := scope.WithReadScope(ctx, func(ctx context.Context) error {
		var err error
		value, err = read(ctx)
		return err
	})
	return value, err
}
