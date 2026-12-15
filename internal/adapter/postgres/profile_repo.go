package postgres

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/domain/profile"
)

type profileRepo struct{ s *Store }

func profileFromRow(r sqlc.GetProfileByEntityIDRow) (*profile.Profile, error) {
	p := &profile.Profile{EntityID: r.EntityID, Tagline: r.Tagline, Description: r.Description, UpdatedAt: r.UpdatedAt}
	if r.DisplayName != nil { // an unnamed room
		p.DisplayName = *r.DisplayName
	}
	if len(r.Location) > 0 {
		if err := json.Unmarshal(r.Location, &p.Location); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (r *profileRepo) FindByEntityID(ctx context.Context, entityID uuid.UUID) (*profile.Profile, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (*profile.Profile, error) {
		row, err := bound.q.GetProfileByEntityID(ctx, entityID)
		if err != nil {
			return nil, mapErr(err)
		}
		return profileFromRow(row)
	})
}
