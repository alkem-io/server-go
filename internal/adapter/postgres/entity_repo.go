package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type entityRepo struct{ s *Store }

func entityFromRow(r sqlc.Entity) *entity.Entity {
	return &entity.Entity{
		ID:        r.ID,
		Type:      entity.Type(r.EntityType),
		ParentID:  r.ParentID,
		Handle:    r.Handle,
		CreatedAt: r.CreatedAt,
	}
}

func (r *entityRepo) FindByID(ctx context.Context, id uuid.UUID) (*entity.Entity, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (*entity.Entity, error) {
		row, err := bound.q.GetEntityByID(ctx, id)
		if err != nil {
			return nil, mapErr(err)
		}
		return entityFromRow(row), nil
	})
}

func (r *entityRepo) FindAncestors(ctx context.Context, id uuid.UUID) ([]*entity.AncestorEntry, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) ([]*entity.AncestorEntry, error) {
		rows, err := bound.q.GetEntityAncestors(ctx, id)
		if err != nil {
			return nil, mapErr(err)
		}
		out := make([]*entity.AncestorEntry, len(rows))
		for i, row := range rows {
			out[i] = &entity.AncestorEntry{
				Entity: entity.Entity{
					ID:        row.ID,
					Type:      entity.Type(row.EntityType),
					ParentID:  row.ParentID,
					Handle:    row.Handle,
					CreatedAt: row.CreatedAt,
				},
				Depth: int(row.Depth),
			}
		}
		return out, nil
	})
}
