package postgres

import (
	"context"
	"maps"
	"slices"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// ListActorsAdmin satisfies app.ActorAdminRepository: the page of first rows in app.CollectPage rounds, whether a row
// follows it, and the total in its own statement when filter.Total selects it.
func (s *Store) ListActorsAdmin(ctx context.Context, filter app.ActorAdminFilter, first int, after *app.ActorAdminCursor) ([]app.ActorAdminRow, bool, int, error) {
	type page struct {
		rows    []app.ActorAdminRow
		hasNext bool
		total   int
	}
	read, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (p page, err error) {
		types := make([]sqlc.AuthzEntityType, len(filter.Types))
		for i, entityType := range filter.Types {
			types[i] = sqlc.AuthzEntityType(entityType)
		}
		slices.Sort(types) // the round walks each kind once
		types = slices.Compact(types)
		params := sqlc.ListActorsAdminParams{
			Types: types, Terms: filter.Terms, Email: filter.Email, Verification: filter.Verification, Status: filter.Status,
			PlatformRole: filter.PlatformRole, DiscoveryScope: filter.DiscoveryScope, HasAccount: filter.HasAccount,
			Listed: filter.Listed, CanAcceptTransfer: filter.CanAcceptTransfer, OldestFirst: filter.OldestFirst, NameOrEmail: filter.NameOrEmail,
		}
		if after != nil {
			params.AfterHandle, params.AfterCreated, params.AfterID = &after.Handle, after.CreatedAt, &after.ID
		}
		kept := 0
		p.rows, p.hasNext, err = app.CollectPage(ctx, first, func(ctx context.Context, span int) (read app.RoundRead[app.ActorAdminRow], err error) {
			// the window faces only the rows the page and its next-page row still need
			params.Span, params.Need = int32(span), int32(first+1-kept) //nolint:gosec // spans start at the clamped page size
			rows, err := bound.q.ListActorsAdmin(ctx, params)
			if err != nil {
				return read, mapErr(err)
			}
			if read.Rows, read.Read, err = actorAdminRows(rows); err != nil || len(rows) == 0 {
				return read, err
			}
			kept += len(read.Rows)
			if last := rows[len(rows)-1]; last.ID != nil {
				params.AfterHandle, params.AfterCreated, params.AfterID = last.Handle, last.CreatedAt, last.ID
			}
			return read, nil
		})
		if err != nil || !filter.Total {
			return p, err
		}
		total, err := bound.q.ListActorsAdminTotal(ctx, sqlc.ListActorsAdminTotalParams{
			Types: types, Terms: filter.Terms, Email: filter.Email, Verification: filter.Verification, Status: filter.Status,
			PlatformRole: filter.PlatformRole, DiscoveryScope: filter.DiscoveryScope, HasAccount: filter.HasAccount,
			Listed: filter.Listed, CanAcceptTransfer: filter.CanAcceptTransfer, NameOrEmail: filter.NameOrEmail,
		})
		p.total = int(total.TotalCount)
		return p, mapErr(err)
	})
	if err != nil {
		return nil, false, 0, err
	}
	return read.rows, read.hasNext, read.total, nil
}

// ListableActorKinds satisfies app.ActorAdminRepository.
func (s *Store) ListableActorKinds(context.Context) (map[app.AuthorizationEntityType]app.AuthorizationPrivilege, error) {
	if s.registry.adminActorKinds == nil {
		return nil, domain.ErrKindUnbound
	}
	return maps.Clone(s.registry.adminActorKinds), nil
}

// actorAdminRows reads a round's windowed rows and how many candidates the round read; the control row of an empty round
// still carries the admission.
func actorAdminRows(rows []sqlc.ListActorsAdminRow) (result []app.ActorAdminRow, scanned int, err error) {
	for _, r := range rows {
		if !*r.Admitted {
			return nil, 0, domain.ErrForbidden
		}
		if r.ID == nil {
			continue
		}
		scanned++
		if !r.Passes {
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
	return result, scanned, nil
}
