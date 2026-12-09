package resolver

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
)

// ── Query ────────────────────────────────────────────────────────────────────

func (r *queryResolver) Plans(ctx context.Context, scope *model.PlanScope) ([]model.Plan, error) {
	var s *app.AuthorizationEntityType
	if scope != nil {
		v := app.AuthorizationEntityType(strings.ToLower(string(*scope)))
		s = &v
	}
	plans, err := r.Svc.Plan.Plans(ctx, s)
	if err != nil {
		return nil, err
	}
	out := make([]model.Plan, len(plans))
	for i, p := range plans {
		out[i] = mapAppPlan(p)
	}
	return out, nil
}

// ── Mutations ────────────────────────────────────────────────────────────────

func (r *mutationResolver) UpsertPlan(ctx context.Context, input model.PlanInput) (*model.Plan, error) {
	var entJSON json.RawMessage
	if input.Entitlements != nil {
		b, err := json.Marshal(input.Entitlements)
		if err != nil {
			return nil, err
		}
		entJSON = b
	}
	var pricingJSON json.RawMessage
	if input.Pricing != nil {
		b, err := json.Marshal(input.Pricing)
		if err != nil {
			return nil, err
		}
		pricingJSON = b
	}
	var sortOrder *int32
	if input.SortOrder != nil {
		v := int32(*input.SortOrder) //#nosec G115 -- GraphQL int is bounded by schema
		sortOrder = &v
	}
	plan, err := r.Svc.Plan.UpsertPlan(ctx, app.UpsertPlanInput{
		ID:              input.ID,
		Name:            input.Name,
		Scope:           app.AuthorizationEntityType(strings.ToLower(string(input.Scope))),
		Tier:            input.Tier,
		SortOrder:       sortOrder,
		Enabled:         input.Enabled,
		RequiresContact: input.RequiresContact,
		AutoAssignTo:    input.AutoAssignTo,
		Pricing:         pricingJSON,
		Entitlements:    entJSON,
	})
	if err != nil {
		return nil, err
	}
	result := mapAppPlan(plan)
	return &result, nil
}

func (r *mutationResolver) DeletePlan(ctx context.Context, id uuid.UUID) (bool, error) {
	if err := r.Svc.Plan.DeletePlan(ctx, id); err != nil {
		return false, err
	}
	return true, nil
}

func (r *mutationResolver) AssignPlan(ctx context.Context, input model.PlanAssignInput) (*model.PlanAssignment, error) {
	assignment, err := r.Svc.Plan.AssignPlan(ctx, app.AssignPlanInput{
		PlanID:      input.Plan,
		TargetID:    input.Target,
		ExpiresAt:   input.ExpiresAt,
		ExternalRef: input.ExternalRef,
	})
	if err != nil {
		return nil, err
	}
	plan, err := r.Svc.Plan.GetPlanByID(ctx, assignment.PlanID)
	if err != nil {
		return nil, err
	}
	mp := mapAppPlan(plan)
	return &model.PlanAssignment{
		ID:          assignment.ID,
		Plan:        &mp,
		AssignedAt:  assignment.AssignedAt,
		ExpiresAt:   assignment.ExpiresAt,
		ExternalRef: assignment.ExternalRef,
	}, nil
}

func (r *mutationResolver) RevokePlan(ctx context.Context, id uuid.UUID) (bool, error) {
	if err := r.Svc.Plan.RevokePlan(ctx, id); err != nil {
		return false, err
	}
	return true, nil
}

// ── mapping ──────────────────────────────────────────────────────────────────

func mapAppPlan(p *app.Plan) model.Plan {
	mp := model.Plan{
		ID:              p.ID,
		Name:            p.Name,
		Scope:           model.PlanScope(strings.ToUpper(string(p.Scope))),
		Tier:            p.Tier,
		SortOrder:       int(p.SortOrder),
		Enabled:         p.Enabled,
		RequiresContact: p.RequiresContact,
		AutoAssignTo:    p.AutoAssignTo,
		Entitlements:    make([]model.Entitlement, len(p.Entitlements)),
	}
	if p.Pricing != nil {
		_ = json.Unmarshal(p.Pricing, &mp.Pricing)
	}
	for i, e := range p.Entitlements {
		var limit *int
		if e.Quantity != nil {
			v := int(*e.Quantity)
			limit = &v
		}
		mp.Entitlements[i] = model.Entitlement{Name: e.Name, Limit: limit}
	}
	return mp
}
