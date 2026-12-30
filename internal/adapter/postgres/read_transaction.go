package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) WithReadTransaction(ctx context.Context, read func(context.Context, *BoundStore) error) error {
	return s.WithReadTransactionOptions(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly}, read)
}

type readScopeKey struct{}

type readScope struct {
	source *pgscope.Source
	store  *BoundStore
}

func (s *Store) WithQueryRead(ctx context.Context, read func(context.Context) error) error {
	return mapErr(s.source.QueryOperation(ctx, s.transactionBound, read))
}

// WithReadScope runs a request's reads in one READ ONLY REPEATABLE READ snapshot, which takes no lock and cannot fail on
// serialization: its page, views and faces agree.
// The scope also holds a card statement's post and document faces for its later face reads (cardFaceRows).
func (s *Store) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return s.WithReadTransactionOptions(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, scoped *BoundStore) error {
		ctx = context.WithValue(ctx, cardFacesKey{}, &cardFaceRows{})
		return withStandingBatch(context.WithValue(ctx, readScopeKey{}, readScope{source: s.source, store: scoped}), scoped, read)
	})
}

func (s *Store) WithReadTransactionOptions(ctx context.Context, options pgx.TxOptions, read func(context.Context, *BoundStore) error) error {
	if options.AccessMode != "" && options.AccessMode != pgx.ReadOnly {
		return domain.ErrInvalid
	}
	options.AccessMode = pgx.ReadOnly
	actor := app.ActorFrom(ctx)
	identity := app.ActingIdentity{Requester: actor.Requester, Effective: actor.Effective}
	if scope, ok := ctx.Value(readScopeKey{}).(readScope); ok {
		if !s.source.Same(scope.source) {
			return domain.ErrInvalid
		}
		return scope.store.WithReadTransactionOptions(context.WithValue(ctx, readScopeKey{}, nil), options, read)
	}
	if err := pgscope.CheckIdentity(ctx, identity); err != nil {
		return err
	}

	if s.view != nil {
		return s.view.Use(ctx, func(ctx context.Context, view *pgscope.View) error { return read(ctx, s.BindView(view)) })
	}
	return mapErr(s.source.Read(ctx, s.transactionBound, options, func(ctx context.Context, view *pgscope.View) error {
		return read(ctx, s.BindView(view))
	}))
}

// WithSnapshot runs fn in one READ ONLY REPEATABLE READ transaction: a capture observes its source in one snapshot.
func (s *Store) WithSnapshot(ctx context.Context, fn func(context.Context, app.Transaction) error) error {
	return s.WithReadTransactionOptions(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, bound *BoundStore) error {
		return fn(ctx, &transaction{BoundStore: bound})
	})
}
