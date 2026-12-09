package resolver

import (
	"context"
	"slices"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
)

func (r *queryResolver) SpaceEvents(ctx context.Context, space uuid.UUID, from, to *time.Time, includeSubspaces *bool, first *int, after *string) (*model.PostConnection, error) {
	if err := mounted(r.Svc.SpaceEvents); err != nil {
		return nil, err
	}
	size := app.SpaceEventsLimit
	if first != nil {
		size = *first
	}
	operation := graphql.GetOperationContext(ctx)
	nodes := connectionNodes(ctx)
	selections := slices.Clone(nodes)
	for _, field := range graphql.CollectFields(operation, nodes, []string{"Post", "Node"}) {
		if field.Name == "space" {
			selections = append(selections, field.Selections...)
		}
	}
	window := app.SpaceEventWindow{Space: space, From: from, To: to, IncludeChildren: includeSubspaces == nil || *includeSubspaces}
	page, err := r.Svc.SpaceEvents.Page(ctx, window, size, after, nodeSelection(operation, selections))
	if err != nil {
		return nil, err
	}
	return spaceEventConnection(page)
}

func spaceEventConnection(page *app.SpaceEventPage) (*model.PostConnection, error) {
	result := &model.PostConnection{Edges: make([]model.PostEdge, 0, len(page.Rows)),
		PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: page.HasPrevious}}
	for i, row := range page.Rows {
		event, err := bootPost(page.Headers[row.ID], page.Headers)
		if err != nil {
			return nil, err
		}
		if event == nil {
			// A concurrent removal or loss of READ can hide a row after the window was selected.
			continue
		}
		if source := page.Headers[row.Space]; source.FaceVisible() {
			event.Space = bootSpace(source, page.Headers)
		}
		result.Edges = append(result.Edges, model.PostEdge{Node: event, Cursor: page.Cursors[i]})
	}
	if len(page.Cursors) > 0 {
		result.PageInfo.StartCursor, result.PageInfo.EndCursor = &page.Cursors[0], &page.Cursors[len(page.Cursors)-1]
	}
	return result, nil
}
