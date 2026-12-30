package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// MembershipMembers reads a roster page in rounds of the page's span, its readable holders up to input.First, and the
// total in its own statement when input.Total selects it.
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
		params := sqlc.GetMembershipActorsParams{Resource: input.Resource, Role: role, ActorType: actorType, Terms: input.Terms,
			AfterID: input.AfterID, AfterName: input.AfterName}
		page := &app.MembershipList{Members: []app.MembershipMember{}}
		err := keysetRounds(ctx, input.First, func(ctx context.Context, span int32) (int, bool, error) {
			params.Span = span
			rows, err := bound.q.GetMembershipActors(ctx, params)
			if err != nil {
				return 0, true, mapErr(err)
			}
			read := 0
			for _, row := range rows {
				if !row.Allowed {
					return 0, true, domain.ErrForbidden
				}
				if row.ActorID == nil {
					continue
				}
				read++
				params.AfterID, params.AfterName = row.ActorID, row.DisplayName
				if *row.Readable && len(page.Members) < int(input.First) {
					roles := make([]string, len(row.Roles))
					for i, role := range row.Roles {
						roles[i] = string(role)
					}
					page.Members = append(page.Members, app.MembershipMember{
						ActorID: *row.ActorID, DisplayName: *row.DisplayName, Roles: roles, JoinedAt: row.JoinedAt,
					})
				}
			}
			return read, len(page.Members) == int(input.First), nil
		})
		if err != nil || !input.Total {
			return page, err
		}
		total, err := bound.q.GetMembershipTotal(ctx, sqlc.GetMembershipTotalParams{Resource: input.Resource, ActorType: actorType,
			Terms: input.Terms, Role: role})
		page.Total = new(int(total))
		return page, mapErr(err)
	})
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
