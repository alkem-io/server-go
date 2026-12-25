package resolver

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/99designs/gqlgen/graphql"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// blueprintResult answers a creation's result through the one node read; faceFields are read with the node whatever the
// response selects (a document's node answers only with its face).
func (r *Resolver) blueprintResult(ctx context.Context, result *app.CopyResult, faceFields ...string) (*model.BlueprintResult, error) {
	var selected graphql.CollectedField
	for _, field := range graphql.CollectFieldsCtx(ctx, nil) {
		if field.Name == "node" {
			selected.Field = field.Field
			selected.Selections = append(selected.Selections, field.Selections...)
		}
	}
	var value model.Node
	if selected.Field != nil {
		operation := graphql.GetOperationContext(ctx)
		selection := nodeSelection(operation, selected.Selections)
		selection.Fields = append(selection.Fields, faceFields...)
		node, headers, err := r.Svc.Boot.Node(ctx, result.Root, selection)
		if err != nil {
			return nil, err
		}
		value, err = boundedNode(operation, selected.Selections, node, headers)
		if err != nil {
			return nil, err
		}
	}
	omissions := make([]model.BlueprintOmission, 0, len(result.Omissions))
	for _, omission := range result.Omissions {
		omissions = append(omissions, model.BlueprintOmission{Path: omission.Path, Code: model.BlueprintOmissionCode(omission.Code)})
	}
	return &model.BlueprintResult{Node: value, Omissions: omissions}, nil
}

// CreateSpace serves createSpace: the intent, then the created root through the one node read.
func (r *mutationResolver) CreateSpace(ctx context.Context, input model.CreateSpaceInput) (*model.BlueprintResult, error) {
	blueprint, err := json.Marshal(input.Blueprint)
	if err != nil {
		return nil, domain.ErrInvalid
	}
	status := ""
	if input.Status != nil {
		status = strings.ToLower(string(*input.Status))
	}
	result, err := r.Svc.SpaceCreate.CreateSpaceIntent(ctx, app.CreateSpaceInput{Parent: input.Parent, Account: input.Account, Plan: input.Plan,
		Handle: input.Handle, Template: input.Template, Blueprint: blueprint, Tutorials: input.Tutorials != nil && *input.Tutorials, Status: status})
	if err != nil {
		return nil, err
	}
	return r.blueprintResult(ctx, result)
}
