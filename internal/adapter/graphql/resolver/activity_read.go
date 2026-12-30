package resolver

import (
	"context"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
)

func (r *queryResolver) Activity(ctx context.Context, space *uuid.UUID, mine *bool, roles []string, types []string, excludeTypes []string, first *int, after *string) (*model.ActivityConnection, error) {
	q := app.ActivityQuery{Space: space, Mine: mine, Roles: roles, Types: types, ExcludeTypes: excludeTypes}
	return r.activityConnection(ctx, q, first, app.ActivityPageLimit, after)
}

func (r *queryResolver) SpaceActivity(ctx context.Context, space uuid.UUID, types []string, first *int, after *string) (*model.ActivityConnection, error) {
	q := app.ActivityQuery{Space: &space, Types: types}
	return r.activityConnection(ctx, q, first, app.SpaceActivityPageLimit, after)
}

func (r *queryResolver) activityConnection(ctx context.Context, q app.ActivityQuery, first *int, maxFirst int, after *string) (*model.ActivityConnection, error) {
	if err := mounted(r.Svc.ActivityRead); err != nil {
		return nil, err
	}
	operation, nodes := graphql.GetOperationContext(ctx), connectionNodes(ctx)
	q.Total = selectsField(operation, "totalCount", graphql.GetFieldContext(ctx).Field.Selections)
	q.MessageText = selectsField(operation, "messageText", nodes...)
	page, err := r.Svc.ActivityRead.Page(ctx, q, referenceSelection(ctx, "Activity", nodes...), firstOr(first), maxFirst, after)
	if err != nil {
		return nil, err
	}
	result := &model.ActivityConnection{Edges: []model.ActivityEdge{}, PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: page.HasPrevious,
		StartCursor: page.Start, EndCursor: page.End}, TotalCount: page.Total}
	for _, row := range page.Rows {
		node, err := activityModel(row.ActivityRow, page.Headers)
		if err != nil {
			return nil, err
		}
		result.Edges = append(result.Edges, model.ActivityEdge{Node: node, Cursor: row.Cursor})
	}
	return result, nil
}

// referenceSelection is what the actor, space, subject and parentPost fields of an Activity or Notification select.
func referenceSelection(ctx context.Context, typeName string, nodes ...ast.SelectionSet) app.SpaceSelection {
	operation := graphql.GetOperationContext(ctx)
	var references []ast.SelectionSet
	parentPost := false
	for _, field := range collectParts(operation, nodes, []string{typeName}) {
		switch field.Name {
		case "actor", "space", "subject":
			references = append(references, field.Selections)
		case "parentPost":
			references = append(references, field.Selections)
			parentPost = true
		}
	}
	if len(references) == 0 {
		return app.SpaceSelection{}
	}
	selection := nodeSelection(operation, references...)
	selection.Parents = selection.Parents || parentPost // the subject document's post is its parent
	return selection
}

func activityModel(row app.ActivityRow, headers map[uuid.UUID]*app.NodeHeader) (*model.Activity, error) {
	subject, err := activitySubjectRef(row.SubjectID, headers)
	if err != nil {
		return nil, err
	}
	node := &model.Activity{ID: row.ID, Type: row.Type, CreatedAt: row.CreatedAt, Payload: map[string]any{}, MessageText: row.MessageText, Subject: subject}
	node.Space = activitySpaceRef(row.ScopeID, headers)
	node.Actor = activityActorRef(row.ActorID, headers)
	if h := headers[row.SubjectID]; h != nil && h.Type == "document" && h.ParentID != nil {
		if parent := headers[*h.ParentID]; parent != nil && parent.Type == "post" {
			if node.ParentPost, err = bootPost(parent, headers); err != nil { // answered on its own READ, else null
				return nil, err
			}
		}
	}
	return node, decodeJSONValue(row.Payload, &node.Payload)
}

func activitySpaceRef(id uuid.UUID, headers map[uuid.UUID]*app.NodeHeader) *model.Space {
	if h := headers[id]; h != nil && h.Type == "space" && visibleHeader(h) {
		return bootSpace(h, headers)
	}
	return nil
}

func activityActorRef(id uuid.UUID, headers map[uuid.UUID]*app.NodeHeader) model.Actor {
	if h := headers[id]; h != nil && h.Details.IsActor && visibleHeader(h) {
		return bootActor(h, headers)
	}
	return nil
}

func activitySubjectRef(id uuid.UUID, headers map[uuid.UUID]*app.NodeHeader) (model.Node, error) {
	if h := headers[id]; h != nil && h.FaceVisible() && h.IsBootNode() {
		return bootNode(h, headers)
	}
	return nil, nil
}
