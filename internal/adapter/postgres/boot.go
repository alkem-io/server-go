package postgres

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

func (s *Store) ReadTemplates(ctx context.Context, query app.TemplateQuery) (*app.TemplateSet, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (*app.TemplateSet, error) {
		rows, err := bound.q.ReadTemplates(ctx, sqlc.ReadTemplatesParams{Scope: query.Scope, Kinds: query.Kinds, Terms: query.Terms,
			Defaults: query.Defaults, AfterAt: query.AfterAt, AfterID: query.AfterID, Page: query.Page})
		if err != nil {
			return nil, fmt.Errorf("templates: %w", mapErr(err))
		}
		set := &app.TemplateSet{}
		for _, row := range rows {
			set.ScopeRead, set.ScopeFace, set.Total, set.IDs, set.Created = row.ScopeRead, row.ScopeFace, int(row.Total), row.Ids, row.Created
			if row.Slot != nil {
				set.Slots = append(set.Slots, app.TemplateDefault{Slot: *row.Slot, StageID: row.StageID, StageName: row.StageName, TemplateID: row.TemplateID})
			}
		}
		slices.SortFunc(set.Slots, func(a, b app.TemplateDefault) int {
			if order := cmp.Compare(a.Slot, b.Slot); order != 0 || a.StageID == nil || b.StageID == nil {
				return order
			}
			return bytes.Compare(a.StageID[:], b.StageID[:])
		})
		return set, nil
	})
}

// BatchSpaceEntitlements loads space_entitlements for all supplied space IDs in
// one query using a LATERAL join on the space_entitlements function.
func (s *Store) BatchSpaceEntitlements(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]app.SpaceEntitlement, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID][]app.SpaceEntitlement, error) {
		// loadSpaceExtras submits only nonempty space batches.
		rows, err := bound.db.Query(ctx,
			`SELECT u.id, se.entitlement, se.quantity, NULL::int AS usage
		 FROM unnest($1::uuid[]) AS u(id)
		 CROSS JOIN LATERAL space_entitlements(u.id) AS se`,
			ids)
		if err != nil {
			return nil, fmt.Errorf("BatchSpaceEntitlements: %w", err)
		}
		defer rows.Close()
		result := make(map[uuid.UUID][]app.SpaceEntitlement, len(ids))
		for rows.Next() {
			var spaceID uuid.UUID
			var name string
			var qty *int32
			var usage *int32
			if err := rows.Scan(&spaceID, &name, &qty, &usage); err != nil {
				return nil, fmt.Errorf("BatchSpaceEntitlements scan: %w", err)
			}
			result[spaceID] = append(result[spaceID], app.SpaceEntitlement{Name: name, Quantity: qty, Usage: usage})
		}
		return result, rows.Err()
	})
}

// BatchSpacePlanAssignments loads plan_assignment rows for all supplied space IDs
// in one query.
func (s *Store) BatchSpacePlanAssignments(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]app.SpacePlanAssignment, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID][]app.SpacePlanAssignment, error) {
		// loadSpaceExtras submits only nonempty space batches.
		rows, err := bound.db.Query(ctx,
			`SELECT pa.target_entity_id, pa.id, pa.assigned_at, pa.expires_at, pa.external_ref,
		        lp.id, lp.name, lp.scope, lp.tier, lp.sort_order, lp.enabled, lp.requires_contact, lp.auto_assign_to, lp.pricing,
		        (SELECT COALESCE(jsonb_agg(jsonb_build_object('entitlement', pe.entitlement, 'quantity', pe.quantity)
		           ORDER BY pe.entitlement), '[]'::jsonb) FROM plan_entitlement pe WHERE pe.plan_id = lp.id)
		 FROM plan_assignment pa
		 JOIN license_plan lp ON lp.id = pa.plan_id
		 WHERE pa.target_entity_id = ANY($1::uuid[])
		 ORDER BY pa.target_entity_id, pa.assigned_at, pa.id`,
			ids)
		if err != nil {
			return nil, fmt.Errorf("BatchSpacePlanAssignments: %w", err)
		}
		defer rows.Close()
		result := make(map[uuid.UUID][]app.SpacePlanAssignment, len(ids))
		for rows.Next() {
			var targetID, planID uuid.UUID
			var row app.SpacePlanAssignment
			var name string
			var scope sqlc.AuthzEntityType
			var tier *string
			var sortOrder int32
			var enabled, requiresContact bool
			var autoAssignTo []sqlc.AuthzEntityType
			var pricing []byte
			var entitlements any
			if err := rows.Scan(&targetID, &row.ID, &row.AssignedAt, &row.ExpiresAt, &row.ExternalRef,
				&planID, &name, &scope, &tier, &sortOrder, &enabled, &requiresContact, &autoAssignTo, &pricing, &entitlements); err != nil {
				return nil, fmt.Errorf("BatchSpacePlanAssignments scan: %w", err)
			}
			plan, err := mapPlanRow(planID, name, scope, tier, sortOrder, enabled, requiresContact, autoAssignTo, pricing, entitlements)
			if err != nil {
				return nil, err
			}
			row.Plan = plan
			result[targetID] = append(result[targetID], row)
		}
		return result, rows.Err()
	})
}
