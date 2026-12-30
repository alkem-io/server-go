package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// MembershipMembers reads a roster page in app.CollectPage rounds, its first input.First readable holders and whether
// one follows them, and the total in its own statement when input.Total selects it.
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
		page := &app.MembershipList{}
		var err error
		page.Members, page.HasNext, err = app.CollectPage(ctx, input.First, func(ctx context.Context, span int) (read app.RoundRead[app.MembershipMember], err error) {
			params.Span = int32(span) // #nosec G115 -- a span is the page size plus one, doubled after each full round.
			rows, err := bound.q.GetMembershipActors(ctx, params)
			if err != nil {
				return read, mapErr(err)
			}
			if len(rows) != 0 && !rows[0].Allowed {
				return read, domain.ErrForbidden
			}
			return app.SpanRead(rows, func(r sqlc.GetMembershipActorsRow) bool { return r.Readable != nil && *r.Readable },
				func(r sqlc.GetMembershipActorsRow) app.MembershipMember {
					roles := make([]string, len(r.Roles))
					for i, role := range r.Roles {
						roles[i] = string(role)
					}
					return app.MembershipMember{ActorID: *r.ActorID, DisplayName: *r.DisplayName, Roles: roles, JoinedAt: r.JoinedAt}
				},
				func(r sqlc.GetMembershipActorsRow) { params.AfterID, params.AfterName = r.ActorID, r.DisplayName }), nil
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
