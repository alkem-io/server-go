package resolver

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *mutationResolver) CreateCatalogue(ctx context.Context, input model.CreateCatalogueInput) (model.Node, error) {
	blueprint, _ := json.Marshal(input.Blueprint)
	in := app.NewCatalogue{
		Account: input.Account, Type: app.AuthorizationEntityType(strings.ToLower(string(input.Type))),
		Blueprint: blueprint, Subdomain: input.Subdomain,
	}
	if input.Selection != nil {
		in.Selection = &app.CatalogueSelection{Mode: strings.ToLower(string(input.Selection.Mode)), StatusFilter: catalogueStatuses(input.Selection.StatusFilter)}
	}
	id, err := r.Svc.SpaceCreate.CreateCatalogue(ctx, in)
	if err != nil {
		return nil, err
	}
	return r.rereadNode(ctx, id)
}

func (r *mutationResolver) UpdateCatalogue(ctx context.Context, input model.UpdateCatalogueInput) (model.Node, error) {
	if input.About != nil && len(input.About.Facets) > 0 {
		return nil, domain.ErrInvalid
	}
	profile, err := profilePatch(input.About)
	if err != nil {
		return nil, err
	}
	in := app.CatalogueUpdate{ID: input.ID, Profile: profile, Listed: input.Listed, StatusFilter: catalogueStatuses(input.StatusFilter)}
	if input.SearchVisibility != nil {
		for stored, visibility := range discoveryVisibility {
			if visibility == *input.SearchVisibility {
				in.DiscoveryScope = &stored
				break
			}
		}
	}
	if err := r.Svc.SpaceCreate.UpdateCatalogue(ctx, in); err != nil {
		return nil, err
	}
	return r.rereadNode(ctx, in.ID)
}

func catalogueStatuses(statuses []model.SpaceStatus) []string {
	if statuses == nil {
		return nil
	}
	values := make([]string, len(statuses))
	for i, status := range statuses {
		values[i] = strings.ToLower(string(status))
	}
	return values
}

func (r *mutationResolver) DeleteCatalogue(ctx context.Context, id uuid.UUID) (*model.DeleteResult, error) {
	parent, err := r.Svc.SpaceCreate.RetireCatalogue(ctx, id, false)
	if err != nil {
		return nil, err
	}
	return r.deleteResult(ctx, id, parent)
}
