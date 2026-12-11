package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func connectForPlans(t *testing.T) (*pgxpool.Pool, *Store) {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	return pool, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
}

// These repository controls use privileged construction, without a catalog authorization verdict.
func planRepositoryFixture(t *testing.T) (context.Context, app.PlanRepository, *heldFixtureView, uuid.UUID) {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	user := createTestUser(t, ctx, pool, "plan-"+uuid.NewString(), uuid.NewString()+"@example.test")
	ctx = app.WithActor(ctx, app.ActorContext{Requester: user.UserID, Effective: user.UserID})
	tx := beginFixtureView(t, ctx, pool)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return ctx, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()).BindView(tx.View).Plans(), tx, user.AccountID
}

func TestPlanRepositoryCRUD(t *testing.T) {
	ctx, repo, tx, _ := planRepositoryFixture(t)
	_, err := tx.Exec(ctx, "ANALYZE public.license_plan, public.plan_entitlement")
	require.NoError(t, err)
	name := "plan-" + uuid.NewString()
	ents, err := json.Marshal([]map[string]any{{"entitlement": "account-space-free", "quantity": nil}, {"entitlement": "account-space-plus", "quantity": 10}})
	require.NoError(t, err)
	id, err := repo.UpsertPlan(ctx, app.UpsertPlanInput{Name: name, Scope: "account", Entitlements: ents})
	require.NoError(t, err)
	got, err := repo.GetPlanByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, name, got.Name)
	require.Equal(t, app.AuthorizationEntityType("account"), got.Scope)
	require.Len(t, got.Entitlements, 2)
	scope := app.AuthorizationEntityType("account")
	plans, err := repo.GetPlans(ctx, &scope)
	require.NoError(t, err)
	found := false
	for _, p := range plans {
		if p.ID == id {
			found = true
			require.Len(t, p.Entitlements, 2)
		}
	}
	require.True(t, found)
	other := app.AuthorizationEntityType("space")
	plans, err = repo.GetPlans(ctx, &other)
	require.NoError(t, err)
	for _, p := range plans {
		require.NotEqual(t, id, p.ID)
	}
	require.NoError(t, repo.DeletePlan(ctx, id))
	_, err = repo.GetPlanByID(ctx, id)
	require.ErrorIs(t, err, domain.ErrNotFound)
}

func TestPlanRepositoryDeleteBlockedByAssignment(t *testing.T) {
	ctx, repo, _, account := planRepositoryFixture(t)
	id, err := repo.UpsertPlan(ctx, app.UpsertPlanInput{Name: uuid.NewString(), Scope: "account"})
	require.NoError(t, err)
	_, err = repo.AssignPlan(ctx, app.AssignPlanInput{PlanID: id, TargetID: account})
	require.NoError(t, err)
	require.ErrorIs(t, repo.DeletePlan(ctx, id), domain.ErrForbidden)
}

func TestPlanRepositoryAssignScopeMismatch(t *testing.T) {
	ctx, repo, tx, account := planRepositoryFixture(t)
	id, err := repo.UpsertPlan(ctx, app.UpsertPlanInput{Name: uuid.NewString(), Scope: "account"})
	require.NoError(t, err)
	var space uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Scope Test',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',$2,$3)`,
		"scope-"+uuid.NewString(), account, app.ActorFrom(ctx).Effective).Scan(&space))
	_, err = repo.AssignPlan(ctx, app.AssignPlanInput{PlanID: id, TargetID: space})
	require.ErrorIs(t, err, domain.ErrInvalid)
}

func TestPlanRepositoryRevoke(t *testing.T) {
	ctx, repo, _, account := planRepositoryFixture(t)
	id, err := repo.UpsertPlan(ctx, app.UpsertPlanInput{Name: uuid.NewString(), Scope: "account"})
	require.NoError(t, err)
	assignment, err := repo.AssignPlan(ctx, app.AssignPlanInput{PlanID: id, TargetID: account})
	require.NoError(t, err)
	require.NoError(t, repo.RevokePlan(ctx, assignment.ID))
	_, err = repo.GetPlanAssignment(ctx, assignment.ID)
	require.ErrorIs(t, err, domain.ErrNotFound)
}

func TestAccountBasePlanAutoAssignedOnCreation(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	sfx := uuid.NewString()[:8]
	var basePlanID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO license_plan(name,scope,enabled,sort_order,auto_assign_to)
 VALUES($1,'account',true,0,ARRAY['user'::public.authz_entity_type]) RETURNING id`, "test-base-fc2-"+sfx).Scan(&basePlanID))
	user := createTestUser(t, ctx, pool, "fc2-auto-"+sfx, "fc2-auto-"+sfx+"@test.invalid")
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM plan_assignment pa JOIN license_plan lp ON lp.id=pa.plan_id AND lp.enabled
 WHERE pa.target_entity_id=$1 AND (pa.expires_at IS NULL OR pa.expires_at>now())`, user.AccountID).Scan(&count))
	require.GreaterOrEqual(t, count, 1, "account must have an active plan immediately after creation")
	var selected bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM plan_assignment WHERE plan_id=$1 AND target_entity_id=$2 AND expires_at IS NULL)`, basePlanID, user.AccountID).Scan(&selected))
	require.True(t, selected)
}
