package graphql_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

const transferDocument = `mutation NativeTransferResource($id: UUID!, $account: UUID!) {
  transfer(id: $id, account: $account) { id }
}`

func TestTransferResourceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	config := f.pool.Config().Copy()
	config.ConnConfig.Tracer = postgres.SQLTracer{}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := registeredStore(t, pgscope.New(pool))
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	svc := &app.Services{SpaceWrites: &app.SpaceWriteService{Tx: store}, Boot: &app.BootService{Reader: reader, Repository: store}}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: svc}, Directives: resolver.Directives(),
	}), true, false)
	var target, targetPlan, free uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT id FROM account WHERE id IN (SELECT id FROM entity WHERE parent_id=$1)", f.stranger).Scan(&target))
	exec := func(stmt string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(ctx, stmt, args...)
		require.NoError(t, err)
	}
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO license_plan(name,scope,auto_assign_to)
		VALUES('transfer-free','space','{user}') RETURNING id`).Scan(&free))
	exec(`INSERT INTO plan_entitlement(plan_id,entitlement) VALUES($1,'space-free')`, free)
	exec(`INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES($1,$2)`, free, f.space)
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO license_plan(name,scope) VALUES('transfer-target','account') RETURNING id`).Scan(&targetPlan))
	exec(`INSERT INTO plan_entitlement(plan_id,entitlement,quantity)
		SELECT $1,name,1 FROM unnest(ARRAY['account-space-free','account-innovation-pack','account-innovation-hub','account-virtual-contributor']) name`, targetPlan)
	exec(`INSERT INTO plan_assignment(plan_id,target_entity_id) VALUES($1,$2)`, targetPlan, target)

	pack := func() (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO innovation_pack(id) VALUES(
			create_entity_with_profile('innovation_pack',$1,NULL,'Transfer pack',p_created_by=>$2)) RETURNING id`,
			f.hostAccount, f.admin).Scan(&id))
		return id
	}
	firstPack, secondPack := pack(), pack()
	var hub, vc uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO innovation_hub(id,subdomain) VALUES(
		create_entity_with_profile('innovation_hub',$1,NULL,'Transfer hub',p_created_by=>$2),'transfer-test') RETURNING id`,
		f.hostAccount, f.admin).Scan(&hub))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO agent(id,kind,status,entity_type) VALUES(
		create_entity_with_profile('virtual_contributor',$1,NULL,'Transfer VC',p_created_by=>$2),'vc','ready','virtual_contributor') RETURNING id`,
		f.hostAccount, f.admin).Scan(&vc))

	move := func(actor, id, account uuid.UUID) spaceWriteResponse {
		t.Helper()
		result := f.do(t, actor, transferDocument, map[string]any{"id": id, "account": account})
		require.Positive(t, result.Extensions.SQLQueries)
		require.LessOrEqual(t, result.Extensions.SQLQueries, testkit.Budget(t, transferDocument).MaxSQL)
		return result
	}
	f.refused(t, move(f.stranger, firstPack, target), "FORBIDDEN") // has ACCEPT only
	f.refused(t, move(f.admin, firstPack, target), "FORBIDDEN")    // has OFFER only
	require.Equal(t, f.hostAccount.String(), f.value(t, "SELECT parent_id::text FROM entity WHERE id=$1", firstPack))
	exec(`INSERT INTO credential(actor_id,resource_id,role,issued_by) VALUES($1,$2,'admin',$1)`, f.admin, target)
	f.refused(t, move(f.admin, f.first, target), "VALIDATION")

	for _, id := range []uuid.UUID{f.space, firstPack, hub, vc} {
		result := move(f.admin, id, target)
		require.Empty(t, result.Errors)
		require.JSONEq(t, `{"id":"`+id.String()+`"}`, string(result.Data["transfer"]))
		require.Equal(t, true, f.value(t, "SELECT updated_at > created_at FROM entity WHERE id=$1", id))
		if id == f.space {
			require.Equal(t, target.String(), f.value(t, "SELECT account_id::text FROM space WHERE id=$1", id))
			require.Equal(t, target.String(), f.value(t, "SELECT target_entity_id::text FROM entity_reference WHERE owner_entity_id=$1 AND role='host'", id))
			require.Equal(t, f.space.String(), f.value(t, "SELECT parent_id::text FROM entity WHERE id=$1", f.first))
		} else {
			require.Equal(t, target.String(), f.value(t, "SELECT parent_id::text FROM entity WHERE id=$1", id))
		}
	}
	f.refused(t, move(f.admin, secondPack, target), "ENTITLEMENT")
	require.Equal(t, f.hostAccount.String(), f.value(t, "SELECT parent_id::text FROM entity WHERE id=$1", secondPack))
	require.Empty(t, move(f.admin, firstPack, target).Errors, "a repeat consumes no quota")
	require.Equal(t, int64(0), f.value(t, "SELECT count(*) FROM audit_entry WHERE action='resource_moved'"))

	exec(`INSERT INTO credential(actor_id,resource_id,role,issued_by)
		VALUES($1,platform_id(),'resource-admin',$1),($1,platform_id(),'license-manager',$1)`, f.admin)
	result := move(f.admin, secondPack, target)
	require.Empty(t, result.Errors)
	require.Equal(t, target.String(), f.value(t, "SELECT parent_id::text FROM entity WHERE id=$1", secondPack))
	require.Equal(t, int64(1), f.value(t, `SELECT count(*) FROM audit_entry WHERE action='resource_moved' AND subject_id=$1
		AND payload->>'fromAccountId'=$2 AND payload->>'toAccountId'=$3`, secondPack, f.hostAccount.String(), target.String()))
	result = move(f.admin, f.space, f.hostAccount)
	require.Empty(t, result.Errors)
	require.Equal(t, 10, result.Extensions.SQLQueries, "audited root transfer with the host reference")
}
