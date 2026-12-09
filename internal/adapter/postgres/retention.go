package postgres

import "context"

// RetentionFamilies reads the declared retention families.
func (s *Store) RetentionFamilies(ctx context.Context) ([]string, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]string, error) {
		return bound.q.RetentionFamilies(ctx)
	})
}
