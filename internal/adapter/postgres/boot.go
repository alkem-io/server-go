package postgres

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
)

// ReadTemplates reads a template list and, for a page that selects it, its total: one more round over the whole list.
func (s *Store) ReadTemplates(ctx context.Context, query app.TemplateQuery) (*app.TemplateSet, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (*app.TemplateSet, error) {
		set, err := bound.templateRounds(ctx, query)
		if err == nil && query.Total && query.Page != nil && (query.Scope == nil || set.ScopeRead) {
			var rows []sqlc.ReadTemplatesRow
			if rows, err = bound.q.ReadTemplates(ctx, sqlc.ReadTemplatesParams{Scope: query.Scope, Kinds: query.Kinds, Terms: query.Terms}); err == nil {
				set.Total = int(rows[0].Readable)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("templates: %w", mapErr(err))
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

// templateRounds reads a template page in rounds after the cursor (app.CollectPage, #237): only the readable templates leave
// a round, and the scan position stays in it; a list without a page is one round of every template. A scope the caller
// may not read lists nothing, so its first round ends the list.
func (s *BoundStore) templateRounds(ctx context.Context, query app.TemplateQuery) (*app.TemplateSet, error) {
	params := sqlc.ReadTemplatesParams{Scope: query.Scope, Kinds: query.Kinds, Terms: query.Terms, Defaults: query.Defaults,
		AfterAt: query.AfterAt, AfterID: query.AfterID}
	set := &app.TemplateSet{}
	type template struct {
		id      uuid.UUID
		created time.Time
	}
	round := func(ctx context.Context, span int) (app.RoundRead[template], error) {
		if query.Page != nil {
			params.Span = new(int32(min(span, math.MaxInt32))) // #nosec G115 -- clamped to int32 here.
		}
		rows, err := s.q.ReadTemplates(ctx, params)
		if err != nil {
			return app.RoundRead[template]{}, err
		}
		page := rows[0] // the page row, repeated once for each slot
		set.ScopeRead, set.ScopeFace, set.Total, set.Slots = page.ScopeRead, page.ScopeFace, int(page.Readable), nil
		for _, row := range rows {
			if row.Slot != nil {
				set.Slots = append(set.Slots, app.TemplateDefault{Slot: *row.Slot, StageID: row.StageID, StageName: row.StageName, TemplateID: row.TemplateID})
			}
		}
		read := app.RoundRead[template]{Read: len(page.Ids), Done: query.Page == nil}
		for i, id := range page.Ids {
			if page.Listed[i] {
				read.Rows = append(read.Rows, template{id: id, created: page.Created[i]})
			}
		}
		if n := read.Read; n > 0 {
			params.AfterAt, params.AfterID = &page.Created[n-1], &page.Ids[n-1]
		}
		return read, nil
	}
	var listed []template
	if query.Page == nil {
		read, err := round(ctx, 0)
		if err != nil {
			return nil, err
		}
		listed = read.Rows
	} else {
		var err error
		if listed, set.HasNext, err = app.CollectPage(ctx, int(*query.Page), round); err != nil {
			return nil, err
		}
	}
	for _, row := range listed {
		set.IDs, set.Created = append(set.IDs, row.id), append(set.Created, row.created)
	}
	return set, nil
}

// BatchSpaceEntitlements loads space_entitlements for all supplied space IDs in
// one query using a LATERAL join on the space_entitlements function.
func (s *Store) BatchSpaceEntitlements(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]app.SpaceEntitlement, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID][]app.SpaceEntitlement, error) {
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

// BatchSpacePlanAssignments loads plan_assignment rows for the supplied spaces or accounts
// in one query.
func (s *Store) BatchSpacePlanAssignments(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]app.SpacePlanAssignment, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID][]app.SpacePlanAssignment, error) {
		rows, err := bound.db.Query(ctx,
			`-- name: BatchSpacePlanAssignments :many
		 WITH assignments AS MATERIALIZED (
		  SELECT pa.* FROM unnest($1::uuid[]) AS u(id)
		  CROSS JOIN LATERAL (SELECT * FROM plan_assignment WHERE target_entity_id=u.id OFFSET 0) pa
		 ), plans AS MATERIALIZED (
		  SELECT lp.* FROM license_plan lp
		  WHERE lp.id=ANY(ARRAY(SELECT DISTINCT plan_id FROM assignments))
		 ), entitlement_rows AS MATERIALIZED (
		  SELECT plan_id,entitlement,quantity FROM plan_entitlement WHERE plan_id=ANY(ARRAY(SELECT id FROM plans))
		 ), entitlements AS MATERIALIZED (
		  SELECT plan_id,array_agg(entitlement ORDER BY entitlement) AS names,
		         array_agg(quantity ORDER BY entitlement) AS quantities
		  FROM entitlement_rows GROUP BY plan_id
		 )
		 SELECT pa.target_entity_id,pa.id,pa.assigned_at,pa.expires_at,pa.external_ref,
		        lp.id,lp.name,lp.scope,lp.tier,lp.sort_order,lp.enabled,lp.requires_contact,lp.auto_assign_to,lp.pricing,
		        pe.names,pe.quantities
		 FROM assignments pa JOIN plans lp ON lp.id=pa.plan_id
		 LEFT JOIN entitlements pe ON pe.plan_id=lp.id
		 ORDER BY pa.target_entity_id,pa.assigned_at,pa.id`,
			ids)
		if err != nil {
			return nil, fmt.Errorf("BatchSpacePlanAssignments: %w", err)
		}
		defer rows.Close()
		result := make(map[uuid.UUID][]app.SpacePlanAssignment, len(ids))
		for rows.Next() {
			var targetID uuid.UUID
			var row app.SpacePlanAssignment
			var plan sqlc.LicensePlan
			var entitlements []string
			var quantities []*int32
			if err := rows.Scan(&targetID, &row.ID, &row.AssignedAt, &row.ExpiresAt, &row.ExternalRef,
				&plan.ID, &plan.Name, &plan.Scope, &plan.Tier, &plan.SortOrder, &plan.Enabled, &plan.RequiresContact, &plan.AutoAssignTo, &plan.Pricing,
				&entitlements, &quantities); err != nil {
				return nil, fmt.Errorf("BatchSpacePlanAssignments scan: %w", err)
			}
			row.Plan = planFromRow(plan)
			for i, name := range entitlements {
				row.Plan.Entitlements = append(row.Plan.Entitlements, app.PlanEntitlement{Name: name, Quantity: quantities[i]})
			}
			result[targetID] = append(result[targetID], row)
		}
		return result, rows.Err()
	})
}
