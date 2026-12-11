package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

func (t *graphCreationTx) CatalogueCreation(ctx context.Context, account uuid.UUID, kind app.AuthorizationEntityType) (app.CatalogueCreation, error) {
	row, err := t.q.ReadCatalogueCreation(ctx, sqlc.ReadCatalogueCreationParams{
		EntityType: sqlc.AuthzEntityType(kind), Account: account,
	})
	if err != nil {
		return app.CatalogueCreation{}, mapErr(err)
	}
	privilege, err := credential.ParsePrivilege(row.Privilege)
	if err != nil {
		return app.CatalogueCreation{}, domain.ErrForbidden
	}
	return app.CatalogueCreation{
		Privilege: privilege, Available: row.Available, Listed: row.Listed, DiscoveryScope: row.DiscoveryScope,
	}, nil
}

func (t *graphCreationTx) Hub(ctx context.Context, in app.NewEntity, subdomain string, policy app.CatalogueCreation) error {
	detail, _ := json.Marshal(struct {
		Subdomain      string `json:"subdomain"`
		Listed         bool   `json:"listed"`
		DiscoveryScope string `json:"discovery_scope"`
	}{subdomain, policy.Listed, policy.DiscoveryScope})
	if err := t.q.InsertGraphHub(ctx, sqlc.InsertGraphHubParams{
		Parent: in.Parent, Author: in.Author, ID: in.ID, DisplayName: in.Profile.Name,
		Tagline: in.Profile.Tagline, Description: in.Profile.Description, Detail: detail,
	}); err != nil {
		return mapErr(err)
	}
	return t.referenceCreatedFiles(ctx, in.ID, texts(in.Profile.Description)...)
}

func (t *graphCreationTx) CatalogueType(ctx context.Context, id uuid.UUID) (app.AuthorizationEntityType, error) {
	kind, err := t.q.CatalogueType(ctx, id)
	return app.AuthorizationEntityType(kind), mapErr(err)
}

func (t *graphCreationTx) CatalogueSelection(ctx context.Context, id uuid.UUID, name string) (json.RawMessage, error) {
	value, err := t.q.ReadCatalogueSelection(ctx, sqlc.ReadCatalogueSelectionParams{ID: id, Name: name})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrUnavailable
	}
	return value, mapErr(err)
}

func (t *graphCreationTx) EditCatalogue(ctx context.Context, in app.CatalogueUpdate) error {
	if err := patchProfile(ctx, t.BoundStore, in.ID, in.Profile); err != nil {
		return mapErr(err)
	}
	params := sqlc.TouchCatalogueParams{ID: in.ID, Listed: in.Listed}
	if in.DiscoveryScope != nil {
		params.DiscoveryScope = sqlc.NullDiscoveryScope{DiscoveryScope: sqlc.DiscoveryScope(*in.DiscoveryScope), Valid: true}
	}
	_, err := t.q.TouchCatalogue(ctx, params)
	return mapErr(err)
}

func (t *graphCreationTx) DeletePreflightRows(ctx context.Context, id uuid.UUID, samples int32) (app.DeleteBlockerRows, error) {
	return t.readDeleteBlockers(ctx, sqlc.DeletePreflightRowsParams{Node: id, SampleLimit: samples})
}

func (t *graphCreationTx) ClearTemplateDefaults(ctx context.Context, templates []uuid.UUID) ([]app.ClearedTemplateDefault, error) {
	rows, err := t.q.ClearRetiredTemplateDefaults(ctx, templates)
	out := make([]app.ClearedTemplateDefault, 0, len(rows))
	for _, row := range rows {
		out = append(out, app.ClearedTemplateDefault{Template: *row.TemplateID, Scope: row.OwnerEntityID, Slot: row.Slot, Stage: row.StageID})
	}
	return out, mapErr(err)
}
