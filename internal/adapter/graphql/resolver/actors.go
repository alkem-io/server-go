package resolver

import (
	"context"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *mutationResolver) UpdateActor(ctx context.Context, id uuid.UUID, about *model.UpdateAboutInput, handle *string, tags []string, fields any) (model.Actor, error) {
	if err := mounted(r.Svc.Actor); err != nil {
		return nil, err
	}
	fieldsObject, err := inputObject(fields)
	if err != nil {
		return nil, err
	}
	in := app.UpdateActorInput{ID: id, Handle: handle, Tags: tags, Fields: fieldsObject}
	if in.Profile, err = profilePatch(about); err != nil {
		return nil, err
	}
	if in.Facets, err = aboutFacets(about); err != nil {
		return nil, err
	}
	if err := r.Svc.Actor.UpdateActor(ctx, in); err != nil {
		return nil, err
	}
	return reread(ctx, r.Svc, id, func(n *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader) (model.Actor, error) {
		return bootActor(n, headers), nil
	})
}

func (r *mutationResolver) SetLabels(ctx context.Context, input model.SetLabelsInput) (model.Node, error) {
	if err := mounted(r.Svc.Actor); err != nil {
		return nil, err
	}
	if err := r.Svc.Actor.SetLabels(ctx, app.SetLabelsInput{Entity: input.Entity, ChoiceSet: input.ChoiceSet, Name: input.Name, Values: input.Values}); err != nil {
		return nil, err
	}
	return r.rereadNode(ctx, input.Entity)
}

func (r *mutationResolver) UpsertLink(ctx context.Context, owner uuid.UUID, id *uuid.UUID, role, uri string, title, description *string, file *uuid.UUID, sortOrder *int) (model.Node, error) {
	if err := mounted(r.Svc.Links); err != nil {
		return nil, err
	}
	if err := r.Svc.Links.Upsert(ctx, app.LinkInput{Owner: owner, ID: id, Role: role, URI: uri,
		Title: title, Description: description, File: file, SortOrder: sortOrder}); err != nil {
		return nil, err
	}
	return r.rereadNode(ctx, owner)
}

func (r *mutationResolver) DeleteLink(ctx context.Context, id uuid.UUID) (model.Node, error) {
	if err := mounted(r.Svc.Links); err != nil {
		return nil, err
	}
	owner, err := r.Svc.Links.Delete(ctx, id)
	if err != nil {
		return nil, err
	}
	return r.rereadNode(ctx, owner)
}

// rereadNode projects the owner/actor after a mutation with the ordinary READ
// verdict, so a committed change that removes visibility surfaces as NOT_FOUND.
func (r *mutationResolver) rereadNode(ctx context.Context, id uuid.UUID) (model.Node, error) {
	return reread(ctx, r.Svc, id, bootNode)
}

func reread[T any](ctx context.Context, svc *app.Services, id uuid.UUID, project func(*app.NodeHeader, map[uuid.UUID]*app.NodeHeader) (T, error)) (T, error) {
	var none T
	operation, selections := graphql.GetOperationContext(ctx), graphql.GetFieldContext(ctx).Field.Selections
	n, headers, err := svc.Boot.Node(ctx, id, nodeSelection(operation, selections))
	if err != nil {
		return none, err
	}
	if n == nil {
		return none, domain.ErrNotFound
	}
	if err := checkFace(operation, []ast.SelectionSet{selections}, n); err != nil {
		return none, err
	}
	return project(n, headers)
}
