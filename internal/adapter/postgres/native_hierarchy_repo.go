package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// NativeHierarchy implements app.NativeHierarchyRepository over entity_subtree.
func (s *Store) NativeHierarchy() *NativeHierarchyRepo { return &NativeHierarchyRepo{s: s} }

type NativeHierarchyRepo struct{ s *Store }

func (r *NativeHierarchyRepo) ProjectedDescendants(ctx context.Context, roots []uuid.UUID) (map[uuid.UUID][]uuid.UUID, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID][]uuid.UUID, error) {
		rows, err := bound.q.ProjectedDescendants(ctx, roots)
		if err != nil {
			return nil, fmt.Errorf("projected descendants: %w", err)
		}
		out := make(map[uuid.UUID][]uuid.UUID, len(roots))
		for _, row := range rows {
			out[row.Root] = append(out[row.Root], row.ID)
		}
		return out, nil
	})
}
