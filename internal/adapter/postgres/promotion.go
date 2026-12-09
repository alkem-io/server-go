package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) WithPromotion(ctx context.Context, work func(context.Context, app.PromotionTx) error) error {
	return mapErr(s.inTx(ctx, s.source, func(ctx context.Context, view *scope.View) error {
		return work(ctx, &transaction{BoundStore: s.BindView(view)})
	}))
}

func (t *transaction) SetPromoteFact(ctx context.Context, id uuid.UUID, promote bool) error {
	rows, err := t.q.UpsertPromotion(ctx, sqlc.UpsertPromotionParams{
		ID: id, Promote: promote,
	})
	if err == nil && rows == 0 {
		return domain.ErrNotFound
	}
	return mapErr(err)
}
