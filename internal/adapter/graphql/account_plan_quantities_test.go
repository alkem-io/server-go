package graphql_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// A flag entitlement (NULL quantity) and every stored integer, -1 included, read the same through the account read as
// through the space assignment read.
func TestAccountPlanQuantitiesMatchSpaceAssignments(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	var owner, accountPlan, spacePlan uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT parent_id FROM entity WHERE id=$1", f.hostAccount).Scan(&owner))
	require.NoError(t, f.pool.QueryRow(ctx, "INSERT INTO license_plan(name,scope) VALUES($1,'account') RETURNING id", uuid.NewString()).Scan(&accountPlan))
	require.NoError(t, f.pool.QueryRow(ctx, "INSERT INTO license_plan(name,scope) VALUES($1,'space') RETURNING id", uuid.NewString()).Scan(&spacePlan))
	for _, assign := range []struct{ plan, target uuid.UUID }{{accountPlan, f.hostAccount}, {spacePlan, f.space}} {
		_, err := f.pool.Exec(ctx, `INSERT INTO plan_entitlement(plan_id,entitlement,quantity)
 VALUES($1,'a-flag',NULL),($1,'b-minus-one',-1),($1,'c-minus-five',-5),($1,'d-zero',0)`, assign.plan)
		require.NoError(t, err)
		_, err = f.pool.Exec(ctx, "INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES($1,$2)", assign.plan, assign.target)
		require.NoError(t, err)
	}
	quantity := func(v int32) *int32 { return &v }
	want := []app.PlanEntitlement{{Name: "a-flag"}, {Name: "b-minus-one", Quantity: quantity(-1)},
		{Name: "c-minus-five", Quantity: quantity(-5)}, {Name: "d-zero", Quantity: quantity(0)}}
	of := func(assignments []app.SpacePlanAssignment, plan uuid.UUID) []app.PlanEntitlement {
		for _, assignment := range assignments {
			if assignment.Plan.ID == plan {
				return assignment.Plan.Entitlements
			}
		}
		return nil
	}
	as := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
	require.NoError(t, f.store.WithReadScope(as, func(scoped context.Context) error {
		accounts, err := f.store.ReadActorAccounts(scoped, []uuid.UUID{owner}, nil, []uuid.UUID{owner}, true)
		require.NoError(t, err)
		require.NotNil(t, accounts[owner])
		require.Equal(t, want, of(accounts[owner].Assignments, accountPlan), "account read")
		spaces, err := f.store.BatchSpacePlanAssignments(scoped, []uuid.UUID{f.space})
		require.NoError(t, err)
		require.Equal(t, want, of(spaces[f.space], spacePlan), "space assignment read")
		return nil
	}))
}
