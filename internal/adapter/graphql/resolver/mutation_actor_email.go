package resolver

import (
	"context"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
)

func (r *mutationResolver) AdminChangeEmail(ctx context.Context, user uuid.UUID, email, reason string, approver model.ApproverInput) (*model.AdminEmailChangeResult, error) {
	if err := mounted(r.Svc.EmailChange); err != nil {
		return nil, err
	}
	change, err := r.Svc.EmailChange.Change(ctx, user, email, reason, app.EmailApprover{
		Name: approver.Name, Role: approver.Role, Organization: approver.Organization,
	})
	if err != nil {
		return nil, err
	}
	result := &model.AdminEmailChangeResult{Status: model.AdminEmailChangeStatusCompleted}
	if change.Pending {
		result.Status = model.AdminEmailChangeStatusPending
		return result, nil
	}
	operation := graphql.GetOperationContext(ctx)
	selections := selectedChildren(operation, []ast.SelectionSet{graphql.GetFieldContext(ctx).Field.Selections}, "user")
	if len(selections) != 0 {
		node, headers, err := r.Svc.Boot.Node(ctx, user, nodeSelection(operation, selections...))
		if err != nil {
			return nil, err
		}
		face, err := boundedNode(operation, node, headers, selections...)
		if err != nil {
			return nil, err
		}
		result.User, _ = face.(*model.User)
	}
	return result, nil
}
