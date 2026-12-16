package main

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestAccountPlusFollowsBothPlatformProgrammeRolesOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	faults := &fileFaults{}
	f := newDocumentFixture(t, faults)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'roles-admin')`, f.admin)
	require.NoError(t, err)
	var account, plan uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.member).Scan(&account))

	set := func(target uuid.UUID, roles ...string) []string {
		t.Helper()
		var data struct{ SetPlatformRoles struct{ ID uuid.UUID } }
		codes := f.call(t, f.admin, `mutation($actor:UUID!,$roles:[String!]!){setPlatformRoles(actor:$actor,roles:$roles){id}}`,
			map[string]any{"actor": target, "roles": append([]string{}, roles...)}, &data)
		if len(codes) == 0 {
			require.Equal(t, target, data.SetPlatformRoles.ID)
		}
		return codes
	}
	assignment := func() (id uuid.UUID) {
		t.Helper()
		row := f.pool.QueryRow(ctx, `SELECT coalesce((SELECT id FROM plan_assignment WHERE target_entity_id=$1 AND plan_id=$2
  AND (expires_at IS NULL OR expires_at>now())), '00000000-0000-0000-0000-000000000000'::uuid)`, account, plan)
		require.NoError(t, row.Scan(&id))
		return id
	}
	state := func() [3]int {
		t.Helper()
		var counts [3]int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM credential WHERE actor_id=$1 AND resource_id=platform_id()),
 (SELECT count(*) FROM audit_entry WHERE category='platform_role_assignment' AND subject_id=$1),
 (SELECT count(*) FROM outbox WHERE kind='platform.role.changed.v1' AND aggregate_id=$1)`,
			f.member).Scan(&counts[0], &counts[1], &counts[2]))
		return counts
	}

	const beta, vc = "feature-beta-tester", "feature-vc-campaign"
	start := state()
	require.Equal(t, []string{"UNAVAILABLE"}, set(f.member, beta))
	require.Equal(t, start, state())
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO license_plan(name,scope,tier) VALUES('ACCOUNT_LICENSE_PLUS','account','plus') RETURNING id`).Scan(&plan))
	readFailure := "ReadAccountProgramPlan"
	faults.fail.Store(&readFailure)
	require.NotEmpty(t, set(f.member, beta))
	faults.fail.Store(nil)
	require.Equal(t, start, state())
	assignFailure := "AssignPlan"
	faults.fail.Store(&assignFailure)
	require.NotEmpty(t, set(f.member, beta))
	faults.fail.Store(nil)
	require.Equal(t, start, state())
	require.Equal(t, uuid.Nil, assignment())

	_, err = f.pool.Exec(ctx, `INSERT INTO plan_assignment(target_entity_id,plan_id,expires_at) VALUES($1,$2,now()-interval '1 day')`, account, plan)
	require.NoError(t, err)
	require.Empty(t, set(f.member, beta))
	active := assignment()
	require.NotEqual(t, uuid.Nil, active)
	var issuer uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT assigned_by FROM plan_assignment WHERE id=$1`, active).Scan(&issuer))
	require.Equal(t, f.admin, issuer)
	require.Empty(t, set(f.member, beta, vc))
	require.Equal(t, active, assignment())
	require.Empty(t, set(f.member, vc))
	require.Equal(t, active, assignment())
	beforeRevoke := state()
	faults.fail.Store(&readFailure)
	require.Empty(t, set(f.member, vc))
	faults.fail.Store(nil)
	require.Equal(t, beforeRevoke, state())

	revokeFailure := "RevokePlan"
	faults.fail.Store(&revokeFailure)
	require.NotEmpty(t, set(f.member))
	faults.fail.Store(nil)
	require.Equal(t, beforeRevoke, state())
	require.Equal(t, active, assignment())
	require.Empty(t, set(f.member))
	require.Equal(t, uuid.Nil, assignment())
	var permanent bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM plan_assignment a JOIN license_plan p ON p.id=a.plan_id
 WHERE a.target_entity_id=$1 AND p.enabled AND p.scope='account' AND a.expires_at IS NULL)`, account).Scan(&permanent))
	require.True(t, permanent)

	var imported uuid.UUID
	var expires, assigned time.Time
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO plan_assignment(target_entity_id,plan_id,assigned_by,assigned_at,expires_at)
 VALUES($1,$2,$3,now()-interval '2 weeks',now()+interval '1 week') RETURNING id,expires_at,assigned_at`,
		account, plan, f.member).Scan(&imported, &expires, &assigned))
	require.Empty(t, set(f.member, beta))
	require.Equal(t, imported, assignment())
	var expiryAfter, assignmentTime time.Time
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT assigned_by,expires_at,assigned_at FROM plan_assignment WHERE id=$1`, imported).
		Scan(&issuer, &expiryAfter, &assignmentTime))
	require.Equal(t, f.member, issuer)
	require.Equal(t, expires, expiryAfter)
	require.Equal(t, assigned, assignmentTime)
	require.Empty(t, set(f.member))
	require.Equal(t, uuid.Nil, assignment())

	require.Empty(t, set(f.member, vc))
	active = assignment()
	require.NotEqual(t, uuid.Nil, active)
	require.Empty(t, set(f.member, beta, vc))
	require.Empty(t, set(f.member, beta))
	require.Equal(t, active, assignment())
	require.Empty(t, set(f.member))
	require.Equal(t, uuid.Nil, assignment())

	const third = "feature-virtual-assistant"
	faults.fail.Store(&readFailure)
	require.Empty(t, set(f.member, third))
	faults.fail.Store(nil)
	require.Equal(t, uuid.Nil, assignment())
	require.Empty(t, set(f.member))
	_, err = f.pool.Exec(ctx, `UPDATE entity_type_config
 SET options=jsonb_set(options,'{account_plan_by_platform_role,feature-virtual-assistant}',to_jsonb('ACCOUNT_LICENSE_PLUS'::text))
 WHERE entity_type='user'`)
	require.NoError(t, err)
	require.Empty(t, set(f.member, third))
	require.NotEqual(t, uuid.Nil, assignment())
	require.Empty(t, set(f.member))
	require.Equal(t, uuid.Nil, assignment())

	leave := func(role string) []string {
		t.Helper()
		return f.call(t, f.member, `mutation($resource:UUID!,$role:String!){leave(resource:$resource,role:$role){viewer{id}}}`,
			map[string]any{"resource": entity.PlatformID, "role": role}, &struct{}{})
	}
	require.Empty(t, set(f.member, beta, vc))
	both := assignment()
	require.NotEqual(t, uuid.Nil, both)
	require.Empty(t, leave(beta))
	require.Equal(t, both, assignment())
	require.Equal(t, 1, state()[0])
	require.Empty(t, leave(vc))
	require.Equal(t, uuid.Nil, assignment())
	require.Zero(t, state()[0])

	var organization uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization($1,'Programme roles organization',p_created_by=>$2)->>'organization_id')::uuid`,
		"programme-"+uuid.NewString(), f.admin).Scan(&organization))
	require.Empty(t, set(organization, beta))
	var organizationAssignments int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM plan_assignment a JOIN entity e ON e.id=a.target_entity_id
 WHERE e.parent_id=$1 AND a.plan_id=$2`, organization, plan).Scan(&organizationAssignments))
	require.Zero(t, organizationAssignments)
}
