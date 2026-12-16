package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestInspectAccessCollectsBothGrantPathsAndTheirImplications(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	var operator, subject, target uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,'ops@fixture.invalid','Ops','Inspector','Inspector')->>'user_id')::uuid`).Scan(&operator))
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,'subject@fixture.invalid','Proof','Subject','Subject')->>'user_id')::uuid`).Scan(&subject))
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, subject).Scan(&target))
	_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'operations-admin')`, operator)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO criterion(id,subject_match,mode,resource,view) VALUES(912001,'identity','exact',$1,'direct')`, subject)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade) VALUES
 (912002,$1,912001,'READ',true),(912003,$2,912001,'READ',false),(912004,$1,912001,'READ',false)`, subject, target)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO inheritance(id,target_id,edge,excluded) VALUES(912005,$1,'auth_source','{}')`, target)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO implication(id,target_id,source,output) VALUES(912006,$1,'READ','UPDATE')`, target)
	require.NoError(t, err)
	// Keep the plan witness representative of a keyed entity lookup on the live fixture.
	_, err = pool.Exec(ctx, `SELECT create_user_graph(NULL,'unrelated-'||n||'@fixture.invalid','Unrelated','Actor','Unrelated') FROM generate_series(1,512) n`)
	require.NoError(t, err)
	testkit.AnalyzeBeforeBudget(t, pool)

	store := NewStore(pgscope.New(pool), config.CorePolicy{})
	ops := app.OpsService{Store: store}
	bound := app.WithActor(ctx, app.ActorContext{Requester: operator, Effective: operator})
	ordinary, err := ops.InspectAccess(bound, subject, target, app.AccessInspectionSelection{Privileges: true})
	require.NoError(t, err)
	inspection, err := ops.InspectAccess(bound, subject, target, app.AccessInspectionSelection{Proofs: true})
	require.NoError(t, err)
	require.Equal(t, ordinary.Privileges, inspection.Privileges)
	require.Empty(t, ordinary.Proofs)
	var fixtureProofs []app.AuthorizationProof
	for _, proof := range inspection.Proofs {
		require.NotEqualValues(t, 912004, proof.GrantID, "a noncascading ancestor grant stays on the ancestor")
		if proof.Criterion == 912001 && (proof.Privilege == "READ" || proof.Privilege == "UPDATE") {
			fixtureProofs = append(fixtureProofs, proof)
		}
	}
	implication := int64(912006)
	require.ElementsMatch(t, []app.AuthorizationProof{
		{GrantID: 912002, Criterion: 912001, Origin: subject, Privilege: "READ", Path: []uuid.UUID{subject, target}, BasePrivilege: "READ"},
		{GrantID: 912003, Criterion: 912001, Origin: target, Privilege: "READ", Path: []uuid.UUID{target}, BasePrivilege: "READ"},
		{GrantID: 912002, Criterion: 912001, Origin: subject, Privilege: "UPDATE", Path: []uuid.UUID{subject, target}, BasePrivilege: "READ", ImplicationID: &implication},
		{GrantID: 912003, Criterion: 912001, Origin: target, Privilege: "UPDATE", Path: []uuid.UUID{target}, BasePrivilege: "READ", ImplicationID: &implication},
	}, fixtureProofs)
}

// The ordinary SECURITY DEFINER entry must not expose the privileged proof mode.
func TestOrdinaryAuthorizationCannotRequestInspectionProofs(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	name := pgx.Identifier{"inspection-verdict-" + uuid.NewString()}.Sanitize()
	var visitor, platform uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT id,platform_id() FROM entity WHERE entity_type='anonymous'`).Scan(&visitor, &platform))
	for _, stmt := range []string{
		"CREATE ROLE " + name,
		"GRANT EXECUTE ON FUNCTION public.authz_evaluate(public.authz_demand[],boolean) TO " + name,
		"SET LOCAL ROLE " + name,
	} {
		_, err := tx.Exec(ctx, stmt)
		require.NoError(t, err)
	}
	_, err = tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, visitor.String())
	require.NoError(t, err)
	const call = `SELECT count(*) FROM public.authz_evaluate(ARRAY[ROW($1::uuid,'READ')::public.authz_demand],$2)`
	var rows int
	require.NoError(t, tx.QueryRow(ctx, call, platform, false).Scan(&rows))
	require.Equal(t, 1, rows)
	err = tx.QueryRow(ctx, call, platform, true).Scan(&rows)
	var refusal *pgconn.PgError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, "0A000", refusal.Code)
}
