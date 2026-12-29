package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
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

func (s *Store) StoreAboutCoordinates(ctx context.Context, owner uuid.UUID, location json.RawMessage, point app.Coordinates) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		coordinates, err := json.Marshal(map[string]float64{"lat": point.Latitude, "lng": point.Longitude})
		if err != nil {
			return err
		}
		return bound.q.StoreAboutCoordinates(ctx, sqlc.StoreAboutCoordinatesParams{ID: owner, ObservedLocation: location, Coordinates: coordinates})
	})
}
