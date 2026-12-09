package resolver

import (
	"context"
	"encoding/json"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
)

func (r *mutationResolver) Apply(ctx context.Context, actor, target uuid.UUID, answers any) (*model.MembershipResult, error) {
	if err := mounted(r.Svc.Membership); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(answers)
	if err != nil {
		return nil, &app.ValidationError{Message: "answers: expected an array of answers", Cause: err}
	}
	applied, err := r.Svc.Membership.Apply(ctx, actor, target, raw)
	if err != nil {
		return nil, err
	}
	return r.membershipResult(ctx, applied.Resource, applied.Request)
}

func (r *mutationResolver) JoinSpace(ctx context.Context, actor, space uuid.UUID) (*model.MembershipResult, error) {
	return r.joinMembership(ctx, actor, space, false)
}

func (r *mutationResolver) JoinOrganization(ctx context.Context, actor, organization uuid.UUID) (*model.MembershipResult, error) {
	return r.joinMembership(ctx, actor, organization, true)
}

func (r *mutationResolver) joinMembership(ctx context.Context, actor, target uuid.UUID, organization bool) (*model.MembershipResult, error) {
	if err := r.Svc.Membership.Join(ctx, actor, target, organization); err != nil {
		return nil, err
	}
	return r.membershipResult(ctx, target, uuid.Nil)
}

func (r *mutationResolver) SetPlatformRoles(ctx context.Context, actor uuid.UUID, roles []string) (model.Actor, error) {
	if err := r.Svc.MembershipRoles.SetPlatformRoles(ctx, actor, roles); err != nil {
		return nil, err
	}
	return reread(ctx, r.Svc, actor, func(h *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader) (model.Actor, error) {
		return bootActor(h, headers), nil
	})
}

func (r *mutationResolver) SetPlatformRole(ctx context.Context, actor uuid.UUID, role string, held bool) (uuid.UUID, error) {
	if err := r.Svc.MembershipRoles.SetPlatformRole(ctx, actor, role, held); err != nil {
		return uuid.Nil, err
	}
	return actor, nil
}

func (r *mutationResolver) SetRoles(ctx context.Context, resource, actor uuid.UUID, roles []string) (*model.MembershipResult, error) {
	if err := r.Svc.MembershipRoles.SetRoles(ctx, resource, actor, roles); err != nil {
		return nil, err
	}
	return r.membershipResult(ctx, resource, uuid.Nil)
}

func (r *mutationResolver) Leave(ctx context.Context, resource uuid.UUID, actor *uuid.UUID, role *string) (*model.MembershipResult, error) {
	if err := r.Svc.MembershipRoles.Leave(ctx, resource, actor, role); err != nil {
		return nil, err
	}
	return r.membershipResult(ctx, resource, uuid.Nil)
}

// actorPageSelection is the actor-face selection under a page's path (candidates: edges.node; members: edges.node.actor).
func actorPageSelection(ctx context.Context, path ...string) app.SpaceSelection {
	operation, level := graphql.GetOperationContext(ctx), graphql.GetFieldContext(ctx).Field.Selections
	for _, name := range path {
		next := ast.SelectionSet{}
		for _, field := range graphql.CollectFields(operation, level, nil) {
			if field.Name == name {
				next = append(next, field.Selections...)
			}
		}
		level = next
	}
	selection := app.SpaceSelection{Fields: []string{}, Can: []string{}}
	selectActorFace(operation, level, &selection)
	selectPageMembership(operation, level, &selection)
	return selection
}
