package resolver

import (
	"context"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *queryResolver) Members(ctx context.Context, resource uuid.UUID, role *string, actorType *string, terms *string, first *int, after *string) (*model.MemberConnection, error) {
	input := app.MembershipListInput{Resource: resource, Role: role, ActorType: actorType, Terms: terms,
		Total: selectsField(graphql.GetOperationContext(ctx), "totalCount", graphql.GetFieldContext(ctx).Field.Selections)}
	page, err := r.Svc.Membership.Members(ctx, input, firstOr(first), after, actorPageSelection(ctx, "edges", "node", "actor"))
	if err != nil {
		return nil, err
	}
	result := &model.MemberConnection{Edges: []model.MemberEdge{}, TotalCount: page.Total,
		PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: page.HasPrevious}}
	for _, row := range page.Members {
		header := app.BootDocument(page.Headers).Actor(row.ActorID)
		actor := membershipVisibleActor(header, page.Headers)
		if actor == nil {
			return nil, domain.ErrForbidden
		}
		result.Edges = append(result.Edges, model.MemberEdge{Node: &model.Member{ID: row.ActorID, EntityType: header.Type, Actor: actor, Roles: row.Roles, JoinedAt: row.JoinedAt}, Cursor: app.MembershipMemberCursor(row)})
	}
	if n := len(result.Edges); n > 0 {
		result.PageInfo.StartCursor, result.PageInfo.EndCursor = &result.Edges[0].Cursor, &result.Edges[n-1].Cursor
	}
	return result, nil
}

func (r *queryResolver) RolePolicies(ctx context.Context, resource uuid.UUID) ([]model.RolePolicy, error) {
	rows, err := r.Svc.Membership.RolePolicies(ctx, resource)
	if err != nil {
		return nil, err
	}
	result := make([]model.RolePolicy, 0, len(rows))
	for _, row := range rows {
		result = append(result, model.RolePolicy{Role: row.Role, ActorType: row.ActorType, EntryModes: row.EntryModes,
			MinHolders: row.MinHolders, MaxHolders: row.MaxHolders, Holders: row.Holders})
	}
	return result, nil
}

func (r *queryResolver) Candidates(ctx context.Context, resource uuid.UUID, role string, entry model.CandidateEntry, actorType *string, terms *string, first *int, after *string) (*model.ActorConnection, error) {
	input := app.MembershipListInput{Resource: resource, Role: &role, Entry: string(entry), ActorType: actorType, Terms: terms}
	var page *app.MembershipList
	var err error
	if entry == model.CandidateEntryDirect {
		page, err = r.Svc.MembershipRoles.DirectCandidates(ctx, input, firstOr(first), after, actorPageSelection(ctx, "edges", "node"))
	} else {
		input.Selection = actorPageSelection(ctx, "edges", "node")
		page, err = r.Svc.Membership.Candidates(ctx, input, firstOr(first), after)
	}
	if err != nil {
		return nil, err
	}
	result := &model.ActorConnection{Edges: []model.ActorEdge{},
		PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: page.HasPrevious}}
	for _, row := range page.Members {
		actor := membershipVisibleActor(app.BootDocument(page.Headers).Actor(row.ActorID), page.Headers)
		if actor == nil {
			return nil, domain.ErrForbidden
		}
		result.Edges = append(result.Edges, model.ActorEdge{Node: actor, Cursor: app.MembershipMemberCursor(row)})
	}
	if n := len(result.Edges); n > 0 {
		result.PageInfo.StartCursor, result.PageInfo.EndCursor = &result.Edges[0].Cursor, &result.Edges[n-1].Cursor
	}
	return result, nil
}
