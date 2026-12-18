package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestLicensingReadsRefuseIncompleteIdentity(t *testing.T) {
	t.Parallel()
	store := NewStore(pgscope.New(testkit.RegistryDatabase(t)), deploymentconfig.DefaultCorePolicy())
	repo := store.Plans()
	id := uuid.New()
	ctx := app.WithActor(context.Background(), app.ActorContext{Effective: id})
	for _, tc := range []struct {
		name string
		read func() error
	}{
		{"plans", func() error { _, err := repo.GetPlans(ctx, nil); return err }},
		{"plan", func() error { _, err := repo.GetPlanByID(ctx, id); return err }},
		{"assignment", func() error { _, err := repo.GetPlanAssignment(ctx, id); return err }},
		{"target", func() error { _, err := repo.GetTargetEntityType(ctx, id); return err }},
		{"entitlements", func() error { _, err := store.BatchSpaceEntitlements(ctx, []uuid.UUID{id}); return err }},
		{"space assignments", func() error { _, err := store.BatchSpacePlanAssignments(ctx, []uuid.UUID{id}); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) { require.ErrorIs(t, tc.read(), app.ErrActorUnbound) })
	}
}

func TestLicensingReadsReuseRootTransaction(t *testing.T) {
	t.Parallel()
	base, _, actor, account, _ := licensingAdmissionFixture(t)
	_, err := base.Exec(t.Context(), "ANALYZE public.license_plan, public.plan_entitlement")
	require.NoError(t, err)
	cfg := base.Config().Copy()
	cfg.ConnConfig.Tracer = SQLTracer{}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	ctx := app.WithActor(context.Background(), app.ActorContext{Requester: actor, Effective: actor})
	tx := beginFixtureView(t, ctx, pool)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var plan, space, assignment uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, "INSERT INTO license_plan(name,scope) VALUES($1,'space') RETURNING id", uuid.NewString()).Scan(&plan))
	_, err = tx.Exec(ctx, "INSERT INTO plan_entitlement(plan_id,entitlement) VALUES($1,'space-free')", plan)
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(ctx, "SELECT create_space_graph(platform_id(),$1,'Read scope','{\"allow_subspaces\":false,\"allow_callouts\":false,\"inherit_membership\":false,\"subspace_invites\":false,\"parent_rights_policy\":\"closed\",\"allow_platform_support_as_admin\":false,\"visibility\":\"active\"}',$2,$3)", uuid.NewString(), account, actor).Scan(&space))
	require.NoError(t, store.AssignSpaceBasePlansInTx(ctx, tx.View, space, actor, plan))
	require.NoError(t, tx.QueryRow(ctx, "SELECT id FROM plan_assignment WHERE plan_id=$1 AND target_entity_id=$2", plan, space).Scan(&assignment))
	stats := &app.SQLStats{}
	ctx = app.WithSQLStats(ctx, stats)
	repo := store.Plans()
	require.NoError(t, store.BindView(tx.View).WithReadScope(ctx, func(scopedContext context.Context) error {
		t.Run("plans", func(t *testing.T) {
			plans, err := repo.GetPlans(scopedContext, nil)
			require.NoError(t, err)
			ids := make([]uuid.UUID, len(plans))
			for i, row := range plans {
				ids[i] = row.ID
			}
			require.Contains(t, ids, plan)
		})
		t.Run("plan", func(t *testing.T) {
			got, err := repo.GetPlanByID(scopedContext, plan)
			require.NoError(t, err)
			require.Equal(t, plan, got.ID)
		})
		t.Run("assignment", func(t *testing.T) {
			got, err := repo.GetPlanAssignment(scopedContext, assignment)
			require.NoError(t, err)
			require.Equal(t, space, got.TargetEntityID)
		})
		t.Run("target", func(t *testing.T) {
			got, err := repo.GetTargetEntityType(scopedContext, space)
			require.NoError(t, err)
			require.Equal(t, app.AuthorizationEntityType("space"), got)
		})
		t.Run("entitlements", func(t *testing.T) {
			got, err := store.BatchSpaceEntitlements(scopedContext, []uuid.UUID{space})
			require.NoError(t, err)
			require.Contains(t, got[space], app.SpaceEntitlement{Name: "space-free"})
		})
		t.Run("space assignments", func(t *testing.T) {
			got, err := store.BatchSpacePlanAssignments(scopedContext, []uuid.UUID{space})
			require.NoError(t, err)
			ids := make([]uuid.UUID, len(got[space]))
			for i, row := range got[space] {
				ids[i] = row.ID
			}
			require.Contains(t, ids, assignment)
		})
		var requester, effective uuid.UUID
		if err := tx.QueryRow(scopedContext, "SELECT current_setting('app.requester')::uuid,current_setting('app.actor')::uuid").Scan(&requester, &effective); err != nil {
			return err
		}
		require.Equal(t, actor, requester)
		require.Equal(t, actor, effective)
		return nil
	}))
	queries, _ := stats.Snapshot()
	require.Equal(t, 7, queries, "six reads and one identity check; reusing the checked view never rebinds the pair")
	require.Zero(t, stats.Controls(), "the existing intent transaction owns its boundary")
}
