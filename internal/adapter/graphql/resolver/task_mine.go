package resolver

import (
	"context"
	"errors"
	"slices"

	"github.com/99designs/gqlgen/graphql"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/domain"
)

// MyTasks serves the effective viewer's open assigned tasks; totalCount stays null.
func (r *queryResolver) MyTasks(ctx context.Context, first *int, after *string) (*model.PostConnection, error) {
	if err := mounted(r.Svc.MyTasks); err != nil {
		return nil, err
	}
	size := 20
	if first != nil {
		size = *first
	}
	selection := nodeSelection(graphql.GetOperationContext(ctx), connectionNodes(ctx)...)
	// A task's url composes over its board and every ancestor up to the URL root, which the page's one subtree read
	// returns with its parents, as post(id) reads them (PostService.postHeaders).
	selection.Parents = selection.Parents || slices.Contains(selection.Fields, "url")
	result := &model.PostConnection{Edges: []model.PostEdge{}, PageInfo: &model.PageInfo{HasPreviousPage: after != nil}}
	for {
		page, err := r.Svc.MyTasks.Page(ctx, size, after, selection)
		if err != nil {
			return nil, err
		}
		for i, row := range page.Rows {
			task, err := bootPost(page.Headers[row.ID], page.Headers)
			if errors.Is(err, domain.ErrNotFound) { // its space is gone or no longer readable: skipped like a lapsed READ
				continue
			}
			if err != nil {
				return nil, err
			}
			if task != nil { // a READ lost after the candidate read hides the row
				if space := page.Headers[row.Space]; space.FaceVisible() {
					task.Space = bootSpace(space, page.Headers)
				}
				result.Edges = append(result.Edges, model.PostEdge{Node: task, Cursor: page.Cursors[i]})
			}
		}
		result.PageInfo.HasNextPage = page.HasNext
		if len(result.Edges) > 0 || !page.HasNext {
			break
		}
		after = &page.Cursors[len(page.Cursors)-1] // every candidate lost its READ: read on past them, their cursor never leaves
	}
	if n := len(result.Edges); n > 0 { // a boundary cursor never names a task the viewer may no longer READ
		result.PageInfo.StartCursor, result.PageInfo.EndCursor = &result.Edges[0].Cursor, &result.Edges[n-1].Cursor
	}
	return result, nil
}
