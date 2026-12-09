package postgres

import (
	"context"
	"fmt"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
)

func (s *Store) AssignSpaceBasePlansInTx(ctx context.Context, tx *pgscope.View, space, actor, plan uuid.UUID) error {
	if err := s.BindView(tx).q.AssignSpaceBasePlans(ctx, sqlc.AssignSpaceBasePlansParams{
		Space: space, Actor: actor, Plan: plan,
	}); err != nil {
		return fmt.Errorf("assign space creation plans: %w", mapErr(err))
	}
	return nil
}
