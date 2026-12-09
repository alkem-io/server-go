// Package profile is the display identity satellite of any entity:
// typed columns, keyed by entity id. Visuals are its slot
// files.
package profile

import (
	"context"
	"time"

	"github.com/google/uuid"
)

type Profile struct {
	EntityID    uuid.UUID
	DisplayName string
	Tagline     *string
	Description *string
	Location    Location
	UpdatedAt   time.Time
}

type Location struct {
	City    string  `json:"city,omitempty"`
	Country string  `json:"country,omitempty"`
	Lat     float64 `json:"lat,omitempty"`
	Lng     float64 `json:"lng,omitempty"`
}

type Repository interface {
	FindByEntityID(ctx context.Context, entityID uuid.UUID) (*Profile, error)
}
