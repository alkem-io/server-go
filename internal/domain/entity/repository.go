package entity

import (
	"context"

	"github.com/google/uuid"
)

// Repository is the spine port. Implemented by the postgres adapter.
type Repository interface {
	FindByID(ctx context.Context, id uuid.UUID) (*Entity, error)
	// FindAncestors walks parent_id upward to the platform root in one query.
	FindAncestors(ctx context.Context, id uuid.UUID) ([]*AncestorEntry, error)
}
