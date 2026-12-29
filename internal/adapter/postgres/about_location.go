package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (t *transaction) GeocodeCandidates(ctx context.Context, after uuid.UUID, limit int32) ([]uuid.UUID, error) {
	return t.q.GeocodeCandidates(ctx, sqlc.GeocodeCandidatesParams{AfterID: after, PageSize: limit})
}

func (s *Store) AboutLocationToGeocode(ctx context.Context, owner uuid.UUID) (json.RawMessage, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (json.RawMessage, error) {
		location, err := bound.q.AboutLocationToGeocode(ctx, owner)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return location, err
	})
}

// StoreAboutCoordinates adds the point to the address it was geocoded from; an address changed since is left as it is.
func (s *Store) StoreAboutCoordinates(ctx context.Context, owner uuid.UUID, location json.RawMessage, point app.Coordinates) error {
	var address map[string]json.RawMessage
	if err := json.Unmarshal(location, &address); err != nil || address == nil {
		return fmt.Errorf("about location: %w", domain.ErrInvalid)
	}
	var err error
	if address["lat"], err = json.Marshal(point.Latitude); err != nil {
		return err
	}
	if address["lng"], err = json.Marshal(point.Longitude); err != nil {
		return err
	}
	next, err := json.Marshal(address)
	if err != nil {
		return err
	}
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return bound.q.StoreAboutCoordinates(ctx, sqlc.StoreAboutCoordinatesParams{ID: owner, ObservedLocation: location, Location: next})
	})
}
