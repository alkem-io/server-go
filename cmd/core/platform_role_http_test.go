package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestSetPlatformRoleOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	trace := &platformRoleTrace{}
	f := newDocumentFixture(t, trace)
	ctx := t.Context()
	operator, member, rolesAdmin := f.admin, f.member, f.outsider
	var original uuid.UUID
	var originalIssued, originalExpiry time.Time
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO credential(actor_id,resource_id,role,issued_by,created_at,expires_at)
 VALUES($1,platform_id(),'support',$2,now()-interval '1 day',now()+interval '1 day')
 RETURNING id,created_at,expires_at`, member, rolesAdmin).Scan(&original, &originalIssued, &originalExpiry))
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'users-admin'),($2,platform_id(),'roles-admin')`, operator, rolesAdmin)
	require.NoError(t, err)

	set := func(caller, actor uuid.UUID, role string, held bool, privilege string) []string {
		t.Helper()
		trace.demands = nil
		trace.sends = 0
		var data struct{ SetPlatformRole uuid.UUID }
		codes := f.call(t, caller, `mutation($actor:UUID!,$role:String!,$held:Boolean!){
	setPlatformRole(actor:$actor,role:$role,held:$held)
 }`, map[string]any{"actor": actor, "role": role, "held": held}, &data)
		if privilege != "" {
			require.Equal(t, [][]app.AuthorizationDemand{{{Target: entity.PlatformID, Privilege: app.AuthorizationPrivilege(privilege)}}}, trace.demands)
		}
		if len(codes) == 0 {
			require.Equal(t, actor, data.SetPlatformRole)
		}
		budget := 15 // A committed change includes the audit entry’s authorising-role read.
		if !held {
			budget += 2 // Stamp and insert the access change on removal.
		}
		require.LessOrEqual(t, trace.sends, budget, "setPlatformRole %s held=%v", role, held)
		return codes
	}
	const featurePrivilege = "FEATURE_ROLE_ASSIGN"
	const platformPrivilege = "PLATFORM_ROLES_ASSIGN"
	require.Equal(t, []string{"NOT_FOUND"}, set(operator, member, "support", true, platformPrivilege))
	require.Equal(t, []string{"NOT_FOUND"}, set(operator, member, "support", false, platformPrivilege))
	require.Equal(t, []string{"VALIDATION"}, set(operator, member, "absent-role", true, ""))
	require.Equal(t, []string{"NOT_FOUND"}, set(member, rolesAdmin, "feature-virtual-assistant", true, featurePrivilege), "a caller who may assign no role")
	require.Equal(t, []string{"FORBIDDEN"}, set(entity.AnonymousActorID, member, "feature-virtual-assistant", true, ""))
	require.Equal(t, []string{"FORBIDDEN"}, set(operator, operator, "feature-virtual-assistant", true, featurePrivilege))
	require.Empty(t, set(operator, member, "feature-virtual-assistant", true, featurePrivilege))
	require.Empty(t, set(operator, member, "feature-virtual-assistant", true, featurePrivilege))

	var roster struct {
		Members struct {
			Edges []struct {
				Node struct {
					Roles []string
					Actor struct{ ID uuid.UUID }
				}
			}
		}
	}
	require.Empty(t, f.call(t, operator, `query($platform:UUID!){members(resource:$platform,role:"feature-virtual-assistant",first:10){
 edges{node{roles actor{id}}}
}}`, map[string]any{"platform": entity.PlatformID}, &roster))
	require.Len(t, roster.Members.Edges, 1)
	require.Equal(t, member, roster.Members.Edges[0].Node.Actor.ID)
	require.Equal(t, []string{"feature-virtual-assistant"}, roster.Members.Edges[0].Node.Roles)

	require.Empty(t, set(operator, member, "feature-virtual-assistant", false, featurePrivilege))
	require.Empty(t, set(operator, member, "feature-virtual-assistant", false, featurePrivilege))
	var held, issuer uuid.UUID
	var issued, expiry time.Time
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id,issued_by,created_at,expires_at FROM credential
 WHERE actor_id=$1 AND resource_id=platform_id() AND role::text='support'`, member).Scan(&held, &issuer, &issued, &expiry))
	require.Equal(t, original, held)
	require.Equal(t, rolesAdmin, issuer)
	require.Equal(t, originalIssued, issued)
	require.Equal(t, originalExpiry, expiry)
	var audits, facts int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM audit_entry WHERE category='platform_role_assignment' AND subject_id=$1
  AND effective_actor_id=$2 AND outcome='committed'),
 (SELECT count(*) FROM outbox WHERE kind='platform.role.changed.v1' AND aggregate_id=$1)`,
		member, operator).Scan(&audits, &facts))
	require.Equal(t, 2, audits)
	require.Equal(t, 2, facts)

	const beta, campaign = "feature-beta-tester", "feature-vc-campaign"
	var plan uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO license_plan(name,scope,tier) VALUES('ACCOUNT_LICENSE_PLUS','account','plus') RETURNING id`).Scan(&plan))
	assignment := func() uuid.UUID {
		t.Helper()
		var found uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT coalesce((SELECT pa.id FROM plan_assignment pa JOIN entity account ON account.id=pa.target_entity_id
 WHERE account.parent_id=$1 AND pa.plan_id=$2 AND (pa.expires_at IS NULL OR pa.expires_at>now())), '00000000-0000-0000-0000-000000000000'::uuid)`, member, plan).Scan(&found))
		return found
	}
	require.Empty(t, set(operator, member, beta, true, featurePrivilege))
	active := assignment()
	require.NotEqual(t, uuid.Nil, active)
	require.Empty(t, set(operator, member, campaign, true, featurePrivilege))
	require.Equal(t, active, assignment())
	require.Empty(t, set(operator, member, beta, false, featurePrivilege))
	require.Equal(t, active, assignment())
	revokeFailure := "RevokePlan"
	trace.fail.Store(&revokeFailure)
	require.NotEmpty(t, set(operator, member, campaign, false, featurePrivilege))
	trace.fail.Store(nil)
	require.Equal(t, active, assignment())
	var preserved bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM credential WHERE actor_id=$1 AND resource_id=platform_id()
 AND role::text=$2)`, member, campaign).Scan(&preserved))
	require.True(t, preserved)
	var lastFact int64
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT COALESCE(max(id),0) FROM outbox`).Scan(&lastFact))
	require.Empty(t, set(operator, member, campaign, false, featurePrivilege))
	var scope string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload->>'scope' FROM outbox
 WHERE kind='access.changed.v1' AND aggregate_id=$1 AND id>$2`, member, lastFact).Scan(&scope))
	require.Equal(t, "actor", scope)
	require.Equal(t, uuid.Nil, assignment())

	var organization uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization($1,'Role test organization',p_created_by=>$2)->>'organization_id')::uuid`,
		"role-test-"+uuid.NewString(), operator).Scan(&organization))
	require.Empty(t, set(operator, organization, "feature-virtual-assistant", true, featurePrivilege))
	require.Empty(t, set(operator, organization, "feature-virtual-assistant", false, featurePrivilege))

	require.Equal(t, []string{"VALIDATION"}, set(rolesAdmin, member, "audit-reader", true, platformPrivilege))
	require.Equal(t, []string{"VALIDATION"}, set(rolesAdmin, member, "spaces-reader", true, platformPrivilege))
	require.Empty(t, set(rolesAdmin, member, "roles-admin", true, platformPrivilege))
	_, err = f.pool.Exec(ctx, `UPDATE credential_allowed_role SET min_holders=2 WHERE resource_type='platform' AND role::text='roles-admin'`)
	require.NoError(t, err)
	require.Equal(t, []string{"VALIDATION"}, set(rolesAdmin, member, "roles-admin", false, platformPrivilege))
}

type platformRoleTrace struct {
	fileFaults
	demands [][]app.AuthorizationDemand
	sends   int
}

func (t *platformRoleTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	switch data.SQL {
	case "begin", "commit", "rollback":
	default:
		t.sends++
	}
	if strings.Contains(data.SQL, "FROM public.authz_evaluate($1::public.authz_demand[]") {
		t.demands = append(t.demands, data.Args[0].([]app.AuthorizationDemand))
	}
	return t.fileFaults.TraceQueryStart(ctx, conn, data)
}
