package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func licensingAdmissionFixture(t *testing.T) (*pgxpool.Pool, *Store, uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	ctx := context.Background()
	user := createTestUser(t, ctx, pool, "admission-"+uuid.NewString(), uuid.NewString()+"@example.test")
	var accountPlan, spacePlan uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "INSERT INTO license_plan(name,scope) VALUES($1,'account') RETURNING id", uuid.NewString()).Scan(&accountPlan))
	require.NoError(t, pool.QueryRow(ctx, "INSERT INTO license_plan(name,scope) VALUES($1,'space') RETURNING id", uuid.NewString()).Scan(&spacePlan))
	_, err := pool.Exec(ctx, "INSERT INTO plan_entitlement(plan_id,entitlement,quantity) VALUES($1,'account-space-free',1),($2,'space-free',0)", accountPlan, spacePlan)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT $1,$2`, accountPlan, user.AccountID)
	require.NoError(t, err)
	return pool, store, user.UserID, user.AccountID, spacePlan
}
