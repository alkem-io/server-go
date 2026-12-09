package app

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
)

const AboutLocationChanged = "about.location.changed.v1"
const GeocodingCapability = "geocoding"

type Coordinates struct{ Latitude, Longitude float64 }

type GeocodingConsumer struct {
	Actor uuid.UUID
	Read  func(context.Context, uuid.UUID) (json.RawMessage, error)
	Store func(context.Context, uuid.UUID, json.RawMessage, Coordinates) error
	Find  func(context.Context, string, string) (*Coordinates, error)
}

func (c *GeocodingConsumer) Handle(ctx context.Context, event OutboxMessage) error {
	if c.Find == nil { // This deployment has no external geocoder.
		return nil
	}
	ctx = WithActor(ctx, ActorContext{Requester: c.Actor, Effective: c.Actor})
	location, err := c.Read(ctx, event.AggregateID)
	if err != nil || len(location) == 0 {
		return err
	}
	var address struct{ City, Country string }
	if err := json.Unmarshal(location, &address); err != nil {
		return err
	}
	country := strings.TrimSpace(address.Country)
	if country == "" {
		return nil
	}
	point, err := c.Find(ctx, strings.TrimSpace(address.City), country)
	if err != nil || point == nil {
		return err
	}
	return c.Store(ctx, event.AggregateID, location, *point)
}
