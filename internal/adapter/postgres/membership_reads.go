package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (s *Store) MembershipMembers(ctx context.Context, input app.MembershipListInput) (*app.MembershipList, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (*app.MembershipList, error) {
		role := sqlc.NullAuthzRelation{}
		if input.Role != nil {
			role = sqlc.NullAuthzRelation{AuthzRelation: sqlc.AuthzRelation(*input.Role), Valid: true}
		}
		actorType := sqlc.NullAuthzEntityType{}
		if input.ActorType != nil {
			actorType = sqlc.NullAuthzEntityType{AuthzEntityType: sqlc.AuthzEntityType(*input.ActorType), Valid: true}
		}
		rows, err := bound.q.GetMembershipActors(ctx, sqlc.GetMembershipActorsParams{
			Resource: input.Resource, Role: role, ActorType: actorType, Terms: input.Terms,
			AfterID: input.AfterID, AfterName: input.AfterName, PageSize: input.First, WithTotal: input.Total,
		})
		return membershipActorPage(rows, err, input.Total)
	})
}

func membershipActorPage(rows []sqlc.GetMembershipActorsRow, queryErr error, withTotal bool) (*app.MembershipList, error) {
	if queryErr != nil {
		return nil, mapErr(queryErr)
	}
	page := &app.MembershipList{Members: make([]app.MembershipMember, 0, len(rows))}
	for _, row := range rows {
		if !row.Allowed {
			return nil, domain.ErrForbidden
		}
		if withTotal {
			total := int(row.Total)
			page.Total = &total
		}
		if row.ActorID == nil {
			continue
		}
		roles := make([]string, len(row.Roles))
		for i, role := range row.Roles {
			roles[i] = string(role)
		}
		page.Members = append(page.Members, app.MembershipMember{
			ActorID: *row.ActorID, DisplayName: *row.DisplayName, Roles: roles, JoinedAt: row.JoinedAt,
		})
	}
	return page, nil
}

func (s *Store) MembershipRolePolicies(ctx context.Context, resource uuid.UUID) ([]app.MembershipPolicy, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.MembershipPolicy, error) {
		return membershipPolicies(bound.q.GetRolePolicies(ctx, resource))
	})
}

func membershipPolicies(rows []sqlc.GetRolePoliciesRow, queryErr error) ([]app.MembershipPolicy, error) {
	if queryErr != nil {
		return nil, mapErr(queryErr)
	}
	policies := make([]app.MembershipPolicy, 0, len(rows))
	for _, row := range rows {
		if !row.Allowed {
			return nil, domain.ErrForbidden
		}
		if !row.Role.Valid {
			continue
		}
		var actorType string
		if row.ActorMatch.AuthzActorMatch == sqlc.AuthzActorMatchAny {
			actorType = "*"
		} else {
			actorType = string(row.ActorType.AuthzEntityType)
		}
		policies = append(policies, app.MembershipPolicy{
			Role: string(row.Role.AuthzRelation), ActorType: actorType, EntryModes: row.EntryModes,
			MinHolders: membershipHolderLimit(row.MinHolders), MaxHolders: membershipHolderLimit(row.MaxHolders), Holders: int(*row.Holders),
		})
	}
	return policies, nil
}

func membershipHolderLimit(value *int32) *int {
	if value == nil {
		return nil
	}
	result := int(*value)
	return &result
}
