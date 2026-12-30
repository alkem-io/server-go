package resolver

import (
	"context"

	"github.com/99designs/gqlgen/graphql"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// libraryCatalogue is the innovation library's pack or hub page: promoted first, then newest, with the
// exact total. The platform scope is the admin list and a pack's account scope is the discovery-filtered picker (013 F042).
func (r *queryResolver) libraryCatalogue(ctx context.Context, filter model.LibraryFilter, first *int, after *string) (*model.NodeConnection, error) {
	admin := filter.Scope != nil && *filter.Scope == entity.PlatformID
	if filter.Scope != nil && !admin && filter.ItemType != model.LibraryItemTypeInnovationPack {
		return nil, domain.ErrUnavailable
	}
	query := app.LibraryCatalogueQuery{EntityType: map[model.LibraryItemType]string{model.LibraryItemTypeInnovationPack: "innovation_pack",
		model.LibraryItemTypeInnovationHub: "innovation_hub"}[filter.ItemType], Admin: admin, Terms: filter.Terms,
		Total: selectsField(graphql.GetOperationContext(ctx), "totalCount", graphql.GetFieldContext(ctx).Field.Selections)}
	if !admin {
		query.Account = filter.Scope
	}
	face := catalogueNodes[query.EntityType]
	page, err := r.Svc.Boot.LibraryCatalogue(ctx, query, firstOr(first), after, spaceSelection(graphql.GetOperationContext(ctx), connectionNodes(ctx)...))
	if err != nil {
		return nil, err
	}
	result := &model.NodeConnection{TotalCount: &page.Total, Edges: []model.NodeEdge{}, PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: page.HasPrevious}}
	for _, item := range page.Items {
		result.Edges = append(result.Edges, model.NodeEdge{Node: face(page.Headers[item.ID], page.Headers), Cursor: item.Cursor()})
	}
	if n := len(result.Edges); n > 0 {
		result.PageInfo.StartCursor, result.PageInfo.EndCursor = &result.Edges[0].Cursor, &result.Edges[n-1].Cursor
	}
	return result, nil
}
