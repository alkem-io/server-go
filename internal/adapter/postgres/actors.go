package postgres

import (
	"context"
	"maps"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// ListActorsAdmin satisfies app.ActorAdminRepository.
func (s *Store) ListActorsAdmin(ctx context.Context, filter app.ActorAdminFilter, first int, after *app.ActorAdminCursor) ([]app.ActorAdminRow, int, error) {
	rows, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.ListActorsAdminRow, error) {
		types := make([]sqlc.AuthzEntityType, len(filter.Types))
		for i, entityType := range filter.Types {
			types[i] = sqlc.AuthzEntityType(entityType)
		}
		params := sqlc.ListActorsAdminParams{
			Types: types, Terms: filter.Terms, Email: filter.Email, Verification: filter.Verification, Status: filter.Status,
			PlatformRole: filter.PlatformRole, DiscoveryScope: filter.DiscoveryScope, HasAccount: filter.HasAccount,
			Listed: filter.Listed, CanAcceptTransfer: filter.CanAcceptTransfer,
			OldestFirst: filter.OldestFirst, NameOrEmail: filter.NameOrEmail, WithTotal: filter.Total,
			Limit: int32(first), //nolint:gosec // the app requests at most 101 rows, including its next-page sentinel
		}
		if after != nil {
			handle := after.Handle
			if filter.OldestFirst {
				handle = ""
			}
			params.AfterHandle = &handle
			params.AfterCreated = after.CreatedAt
			params.AfterID = &after.ID
		}
		rows, err := bound.q.ListActorsAdmin(ctx, params)
		return rows, mapErr(err)
	})
	if err != nil {
		return nil, 0, err
	}
	return actorAdminRows(rows)
}

// ListableActorKinds satisfies app.ActorAdminRepository.
func (s *Store) ListableActorKinds(context.Context) (map[app.AuthorizationEntityType]app.AuthorizationPrivilege, error) {
	if s.registry.adminActorKinds == nil {
		return nil, domain.ErrKindUnbound
	}
	return maps.Clone(s.registry.adminActorKinds), nil
}

// actorAdminRows reads the page rows and the control row's total, which every row carries, empty continuations included.
func actorAdminRows(rows []sqlc.ListActorsAdminRow) ([]app.ActorAdminRow, int, error) {
	result, total := make([]app.ActorAdminRow, 0, len(rows)), 0
	for _, r := range rows {
		if !*r.Admitted {
			return nil, 0, domain.ErrForbidden
		}
		total = int(r.TotalCount)
		if r.ID == nil {
			continue
		}
		var agentKind *string
		if r.AgentKind.Valid {
			kind := string(r.AgentKind.AuthzEntityKind)
			agentKind = &kind
		}
		handle := ""
		if r.Handle != nil {
			handle = *r.Handle
		}
		displayName := ""
		if r.DisplayName != nil {
			displayName = *r.DisplayName
		}
		result = append(result, app.ActorAdminRow{ID: *r.ID, EntityType: string(r.EntityType.AuthzEntityType), Handle: handle,
			CreatedAt: *r.CreatedAt, DisplayName: displayName, Tagline: r.Tagline, Description: r.Description,
			Email: r.Email, VerificationState: r.VerificationState, AgentKind: agentKind})
	}
	return result, total, nil
}
