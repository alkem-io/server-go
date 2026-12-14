package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

func TestAccountPlanScopeChangeRejectsExistingAssignments(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	var account, plan uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Plan','Scope','Plan scope')->>'account_id')::uuid`, uuid.NewString()+"@example.test").Scan(&account))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO license_plan(name,scope) VALUES($1,'account') RETURNING id`, uuid.NewString()).Scan(&plan))
	_, err := pool.Exec(ctx, `INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT $1,$2`, plan, account)
	require.NoError(t, err)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(ctx, `UPDATE license_plan SET scope='space' WHERE id=$1`, plan)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "AKL02", pgErr.Code)
	require.NoError(t, tx.Rollback(ctx))
	var scope string
	var assignments int
	require.NoError(t, pool.QueryRow(ctx, `SELECT p.scope,count(a.id) FROM license_plan p JOIN plan_assignment a ON a.plan_id=p.id WHERE p.id=$1 AND a.target_entity_id=$2 GROUP BY p.scope`, plan, account).Scan(&scope, &assignments))
	require.Equal(t, "account", scope)
	require.Equal(t, 1, assignments)
}

func TestPlanScopeUsesEntityTypeAndKeepsTargetGuards(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	var actor, account uuid.UUID
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	handle := "plan-domain-" + uuid.NewString()
	require.NoError(t, tx.QueryRow(ctx, `WITH created AS MATERIALIZED (
 SELECT create_user_graph($1,$2,'Scope','Owner','Scope Owner') AS graph)
 SELECT (graph->>'user_id')::uuid,(graph->>'account_id')::uuid FROM created`, handle, handle+"@example.test").Scan(&actor, &account))
	require.NoError(t, tx.Commit(ctx))
	var assigned bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM plan_assignment a
 JOIN license_plan p ON p.id=a.plan_id JOIN entity e ON e.id=a.target_entity_id
 WHERE a.target_entity_id=$1 AND p.scope=e.entity_type AND p.enabled AND a.expires_at IS NULL)`, account).Scan(&assigned))
	require.True(t, assigned, "the original user graph commits with its real account plan guards")

	var plan uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO license_plan(name,scope) VALUES($1,'account') RETURNING id`, uuid.NewString()).Scan(&plan))
	_, err = pool.Exec(ctx, `INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT $1,$2`, plan, account)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT $1,$2`, plan, actor)
	var mismatch *pgconn.PgError
	require.ErrorAs(t, err, &mismatch)
	require.Equal(t, "AKL02", mismatch.Code)
	var assignments int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM plan_assignment WHERE plan_id=$1`, plan).Scan(&assignments))
	require.Equal(t, 1, assignments, "a mismatched target must not add an assignment")

	for _, invalid := range []struct {
		scope any
		state string
	}{{"user", "23514"}, {nil, "23502"}, {"unknown-plan-target", "22P02"}} {
		_, err = pool.Exec(ctx, `INSERT INTO license_plan(name,scope) VALUES($1,$2)`, uuid.NewString(), invalid.scope)
		var refusal *pgconn.PgError
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, invalid.state, refusal.Code)
	}
}
