package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type planRepo struct{ s *Store }

// Plans returns a planRepo that implements app.PlanRepository.
func (s *Store) Plans() app.PlanRepository { return &planRepo{s} }

func (r *planRepo) GetPlans(ctx context.Context, scope *app.AuthorizationEntityType) ([]*app.Plan, error) {
	var rows []sqlc.GetPlansRow
	filter := sqlc.NullAuthzEntityType{}
	if scope != nil {
		filter = sqlc.NullAuthzEntityType{AuthzEntityType: sqlc.AuthzEntityType(*scope), Valid: true}
	}
	err := r.s.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
		var err error
		rows, err = bound.q.GetPlans(ctx, filter)
		return mapErr(err)
	})
	if err != nil {
		return nil, mapErr(err)
	}
	out := make([]*app.Plan, 0, len(rows))
	for _, row := range rows {
		if len(out) == 0 || out[len(out)-1].ID != row.LicensePlan.ID {
			out = append(out, planFromRow(row.LicensePlan))
		}
		if row.HasEntitlement {
			plan := out[len(out)-1]
			plan.Entitlements = append(plan.Entitlements, app.PlanEntitlement{Name: row.Entitlement, Quantity: row.Quantity})
		}
	}
	return out, nil
}

func (r *planRepo) GetPlanByID(ctx context.Context, id uuid.UUID) (*app.Plan, error) {
	var rows []sqlc.GetPlanByIDRow
	err := r.s.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
		var err error
		rows, err = bound.q.GetPlanByID(ctx, id)
		return err
	})
	if err != nil {
		return nil, mapErr(err)
	}
	if len(rows) == 0 {
		return nil, domain.ErrNotFound
	}
	plan := planFromRow(rows[0].LicensePlan)
	for _, row := range rows {
		if row.HasEntitlement {
			plan.Entitlements = append(plan.Entitlements, app.PlanEntitlement{Name: row.Entitlement, Quantity: row.Quantity})
		}
	}
	return plan, nil
}

// UpsertPlan writes the plan and replaces its entitlements in one transaction.
func (r *planRepo) UpsertPlan(ctx context.Context, input app.UpsertPlanInput) (uuid.UUID, error) {
	var planID uuid.UUID
	err := r.s.inTx(ctx, r.s.source, func(ctx context.Context, tx *pgscope.View) error {
		q := r.s.BindView(tx).q
		id, err := writeLicensePlan(ctx, q, input)
		if err != nil {
			return err
		}
		if input.ID != nil {
			if err := checkAccountPlanFloor(ctx, q, sqlc.AccountPlanFloorMissingParams{Plan: &id}); err != nil {
				return err
			}
		}
		planID = id
		if err := q.DeletePlanEntitlements(ctx, id); err != nil {
			return err
		}
		if len(input.Entitlements) > 0 && string(input.Entitlements) != "null" && string(input.Entitlements) != "[]" {
			if err := q.ReplacePlanEntitlements(ctx, sqlc.ReplacePlanEntitlementsParams{
				PlanID:  id,
				Column2: input.Entitlements,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, mapErr(err)
	}
	return planID, nil
}

func writeLicensePlan(ctx context.Context, q *sqlc.Queries, input app.UpsertPlanInput) (uuid.UUID, error) {
	autoAssignTo := make([]sqlc.AuthzEntityType, len(input.AutoAssignTo))
	for i, owner := range input.AutoAssignTo {
		autoAssignTo[i] = sqlc.AuthzEntityType(owner)
	}
	if input.ID == nil {
		return q.CreateLicensePlan(ctx, sqlc.CreateLicensePlanParams{
			Name:            input.Name,
			Scope:           sqlc.AuthzEntityType(input.Scope),
			Tier:            input.Tier,
			SortOrder:       input.SortOrder,
			Enabled:         input.Enabled,
			RequiresContact: input.RequiresContact,
			AutoAssignTo:    autoAssignTo,
			Pricing:         input.Pricing,
		})
	}
	return q.UpdateLicensePlan(ctx, sqlc.UpdateLicensePlanParams{
		ID: *input.ID, Name: input.Name, Scope: sqlc.AuthzEntityType(input.Scope), Tier: input.Tier,
		SortOrder: input.SortOrder, Enabled: input.Enabled, RequiresContact: input.RequiresContact,
		AutoAssignTo: autoAssignTo, Pricing: input.Pricing,
	})
}

// DeletePlan deletes a plan. If active plan_assignment rows reference it, the
// FK ON DELETE RESTRICT fires and we return ErrForbidden.
func (r *planRepo) DeletePlan(ctx context.Context, id uuid.UUID) error {
	return writeOnly(ctx, r.s, func(ctx context.Context, bound *BoundStore) error {
		n, err := bound.q.DeleteLicensePlan(ctx, id)
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && (pgErr.Code == "23503" || pgErr.Code == "23001") &&
				strings.Contains(pgErr.ConstraintName, "plan_assignment") {
				return fmt.Errorf("plan %s has active assignments: %w", id, domain.ErrForbidden)
			}
			return mapErr(err)
		}
		if n == 0 {
			return domain.ErrNotFound
		}
		return nil
	})
}

func (r *planRepo) AssignPlan(ctx context.Context, input app.AssignPlanInput) (*app.PlanAssignment, error) {
	return writeValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (*app.PlanAssignment, error) {
		row, err := bound.q.AssignPlan(ctx, sqlc.AssignPlanParams{
			PlanID:         input.PlanID,
			TargetEntityID: input.TargetID,
			AssignedBy:     input.ActorID,
			ExpiresAt:      input.ExpiresAt,
			ExternalRef:    input.ExternalRef,
		})
		if err != nil {
			return nil, mapErr(err)
		}
		return mapPlanAssignment(row), nil
	})
}

func (r *planRepo) RevokePlan(ctx context.Context, id uuid.UUID) error {
	return writeOnly(ctx, r.s, func(ctx context.Context, bound *BoundStore) error {
		target, err := bound.q.RevokePlan(ctx, id)
		if err != nil {
			return mapErr(err)
		}
		return checkAccountPlanFloor(ctx, bound.q, sqlc.AccountPlanFloorMissingParams{Target: &target})
	})
}

func checkAccountPlanFloor(ctx context.Context, q *sqlc.Queries, input sqlc.AccountPlanFloorMissingParams) error {
	missing, err := q.AccountPlanFloorMissing(ctx, input)
	if err != nil {
		return mapErr(err)
	}
	if missing {
		return fmt.Errorf("account requires an enabled permanent plan: %w", domain.ErrInvalid)
	}
	return nil
}

func (r *planRepo) GetPlanAssignment(ctx context.Context, id uuid.UUID) (*app.PlanAssignment, error) {
	var row sqlc.PlanAssignment
	err := r.s.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
		var err error
		row, err = bound.q.GetPlanAssignment(ctx, id)
		return mapErr(err)
	})
	if err != nil {
		return nil, mapErr(err)
	}
	return mapPlanAssignment(row), nil
}

func (r *planRepo) GetTargetEntityType(ctx context.Context, id uuid.UUID) (app.AuthorizationEntityType, error) {
	var et sqlc.AuthzEntityType
	err := r.s.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
		var err error
		et, err = bound.q.GetTargetEntityType(ctx, id)
		return mapErr(err)
	})
	if err != nil {
		return "", mapErr(err)
	}
	return app.AuthorizationEntityType(et), nil
}

func mapPlanAssignment(row sqlc.PlanAssignment) *app.PlanAssignment {
	return &app.PlanAssignment{
		ID:             row.ID,
		PlanID:         row.PlanID,
		TargetEntityID: row.TargetEntityID,
		AssignedBy:     row.AssignedBy,
		AssignedAt:     row.AssignedAt,
		ExpiresAt:      row.ExpiresAt,
		ExternalRef:    row.ExternalRef,
	}
}

func planFromRow(row sqlc.LicensePlan) *app.Plan {
	owners := make([]string, len(row.AutoAssignTo))
	for i, owner := range row.AutoAssignTo {
		owners[i] = string(owner)
	}
	return &app.Plan{
		ID: row.ID, Name: row.Name, Scope: app.AuthorizationEntityType(row.Scope), Tier: row.Tier,
		SortOrder: row.SortOrder, Enabled: row.Enabled, RequiresContact: row.RequiresContact,
		AutoAssignTo: owners, Pricing: row.Pricing,
	}
}

func mapPlanRow(id uuid.UUID, name string, scope sqlc.AuthzEntityType, tier *string, sortOrder int32, enabled, requiresContact bool, autoAssignTo []sqlc.AuthzEntityType, pricing []byte, entitlementsRaw interface{}) (*app.Plan, error) {
	p := planFromRow(sqlc.LicensePlan{
		ID: id, Name: name, Scope: scope, Tier: tier, SortOrder: sortOrder,
		Enabled: enabled, RequiresContact: requiresContact, AutoAssignTo: autoAssignTo, Pricing: pricing,
	})
	if entitlementsRaw != nil {
		b, err := json.Marshal(entitlementsRaw)
		if err != nil {
			return nil, fmt.Errorf("marshal entitlements: %w", err)
		}
		var rows []struct {
			Entitlement string `json:"entitlement"`
			Quantity    *int32 `json:"quantity"`
		}
		if err := json.Unmarshal(b, &rows); err != nil {
			return nil, fmt.Errorf("unmarshal entitlements: %w", err)
		}
		p.Entitlements = make([]app.PlanEntitlement, len(rows))
		for i, r := range rows {
			p.Entitlements[i] = app.PlanEntitlement{Name: r.Entitlement, Quantity: r.Quantity}
		}
	}
	return p, nil
}

func (r *planRepo) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return r.s.WithReadScope(ctx, read)
}
