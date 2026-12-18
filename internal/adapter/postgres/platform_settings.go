package postgres

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

func (t settingsTx) PatchPlatformSettings(ctx context.Context, attribute, author uuid.UUID, patch json.RawMessage) error {
	owned, err := ownTexts(ctx, t.BoundStore, entity.PlatformID, patch)
	if err != nil {
		return err
	}
	rows, err := t.q.PatchPlatformSettings(ctx, sqlc.PatchPlatformSettingsParams{Setting: attribute, Author: author, Patch: owned[0]})
	if err == nil && rows == 0 {
		return domain.ErrNotFound
	}
	return mapErr(err)
}

func (t settingsTx) SetWellKnownVirtualContributor(ctx context.Context, marker string, actor uuid.UUID, markers []string) ([]app.WellKnownVirtualContributor, error) {
	rows, err := t.q.SetWellKnownVirtualContributor(ctx, sqlc.SetWellKnownVirtualContributorParams{Marker: marker, Contributor: actor, Markers: markers})
	if err != nil {
		return nil, mapErr(err)
	}
	if len(rows) == 0 {
		return nil, domain.ErrNotFound
	}
	result := make([]app.WellKnownVirtualContributor, len(rows))
	for i, row := range rows {
		result[i] = app.WellKnownVirtualContributor{Marker: row.Name, Actor: row.EntityID}
	}
	return result, nil
}

func (t settingsTx) Enqueue(ctx context.Context, events []kind.OutboxEvent) error {
	return (&transaction{t.BoundStore}).Enqueue(ctx, events)
}
