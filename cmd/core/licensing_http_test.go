package main

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestLicensingUmbrellaPrivilegesOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := documentFixtureWithSQLStats(t, true)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'license-manager')`, f.member)
	require.NoError(t, err)
	doc, err := f.store.LoadPublicConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, entity.LicensingID, doc.Pointers.Licensing)
	const query = `query($id:UUID!){node(id:$id){id ... on GenericNode{privileges}}}`
	variables := map[string]any{"id": doc.Pointers.Licensing}
	var result struct {
		Node struct {
			ID         uuid.UUID
			Privileges []string
		}
	}
	require.Empty(t, f.call(t, f.member, query, variables, &result))
	require.Equal(t, entity.LicensingID, result.Node.ID)
	require.Contains(t, result.Node.Privileges, "GRANT")
	require.Empty(t, f.call(t, f.outsider, query, variables, &result))
	require.Equal(t, entity.LicensingID, result.Node.ID)
	require.Contains(t, result.Node.Privileges, "READ")
	require.NotContains(t, result.Node.Privileges, "GRANT")
	var budget struct {
		Extensions struct {
			SQL int `json:"sqlQueries"`
		}
	}
	require.NoError(t, json.Unmarshal(f.graphql(t, ctx, f.member, query, variables).Body.Bytes(), &budget))
	require.Equal(t, 2, budget.Extensions.SQL)

	t.Run("actor privileges and non-face node", func(t *testing.T) {
		type ActorFace struct {
			ID        uuid.UUID
			ActorType string
			About     struct{ DisplayName string }
			Can       *struct{ Privileges []string }
		}
		type response struct {
			Actors struct {
				TotalCount int
				Edges      []struct{ Node ActorFace }
			}
			Node *struct{ ID uuid.UUID }
		}
		const page = `actors(filter:{types:["user"]},first:10){totalCount edges{node{
			id actorType about{displayName} %s
		}}}`
		plainQuery := fmt.Sprintf(page, "")
		canQuery := fmt.Sprintf(page, "can{privileges}")
		var before, selected response
		require.Empty(t, f.call(t, f.member, `query($id:UUID!){`+plainQuery+` node(id:$id){id}}`, variables, &before))
		require.NotEmpty(t, before.Actors.Edges)
		require.Empty(t, f.call(t, f.member, `query($id:UUID!){`+canQuery+
			` node(id:$id){id ... on User{can{privileges}}}}`, variables, &selected))
		require.Equal(t, before.Node, selected.Node)
		require.NotEmpty(t, selected.Actors.Edges)
		for i := range selected.Actors.Edges {
			require.NotNil(t, selected.Actors.Edges[i].Node.Can)
			selected.Actors.Edges[i].Node.Can = nil
		}
		require.Equal(t, before.Actors, selected.Actors)

		var messaging uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='messaging'`).Scan(&messaging))
		actorContext := app.WithActor(ctx, app.ActorContext{Requester: f.member, Effective: f.member})
		pageQuery := app.SubtreeQuery{Root: entity.LicensingID, IncludeRoot: true, IDs: []uuid.UUID{messaging, f.outsider}}
		ordinary, err := f.store.ReadSubtreePage(actorContext, pageQuery, nil, nil, 3)
		require.NoError(t, err)
		pageQuery.Selection = app.SpaceSelection{Fields: []string{"privileges"}, Can: []string{app.PagePrivilegeSet}}
		withPrivileges, err := f.store.ReadSubtreePage(actorContext, pageQuery, nil, nil, 3)
		require.NoError(t, err)
		require.Equal(t, ordinary.Rows, withPrivileges.Rows)
		require.Len(t, withPrivileges.Headers, len(ordinary.Headers))
		for _, id := range []uuid.UUID{messaging, f.outsider} {
			original, updated := ordinary.Headers[id], withPrivileges.Headers[id]
			require.NotNil(t, original)
			require.NotNil(t, updated)
			require.Equal(t, original.Type, updated.Type)
			require.Equal(t, original.ParentID, updated.ParentID)
			require.Equal(t, original.DisplayName, updated.DisplayName)
		}
	})
}

func TestLicensingWritesUseDeclaredPrivilegesAndKeepTheAccountPlanFloor(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	faults := &fileFaults{}
	f := newDocumentFixture(t, faults)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'settings-admin'),($2,platform_id(),'license-manager')`, f.admin, f.member)
	require.NoError(t, err)
	var account, basePlan, baseAssignment uuid.UUID
	var baseName string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.id,p.id,p.name,a.id FROM entity e
 JOIN plan_assignment a ON a.target_entity_id=e.id AND a.expires_at IS NULL
 JOIN license_plan p ON p.id=a.plan_id AND p.enabled AND p.scope='account'
 WHERE e.parent_id=$1 AND e.entity_type='account'`, f.outsider).Scan(&account, &basePlan, &baseName, &baseAssignment))

	const upsert = `mutation($input:PlanInput!){upsertPlan(input:$input){id name enabled entitlements{name limit}}}`
	const assign = `mutation($input:PlanAssignInput!){assignPlan(input:$input){id plan{id} externalRef}}`
	const revoke = `mutation($id:UUID!){revokePlan(id:$id)}`
	const drop = `mutation($id:UUID!){deletePlan(id:$id)}`
	var result struct {
		UpsertPlan struct {
			ID           uuid.UUID
			Enabled      bool
			Entitlements []struct {
				Name  string
				Limit *int
			}
		}
		AssignPlan struct {
			ID          uuid.UUID
			ExternalRef string
		}
		RevokePlan bool
		DeletePlan bool
	}
	payload := map[string]any{"name": "Fixture plan", "scope": "ACCOUNT", "entitlements": []map[string]any{
		{"entitlement": "account-space-plus", "quantity": 3},
		{"entitlement": "account-space-free"},
	}}
	planInput := map[string]any{"input": payload}
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.member, upsert, planInput, &result))
	require.Empty(t, f.call(t, f.admin, upsert, planInput, &result))
	require.True(t, result.UpsertPlan.Enabled)
	require.Len(t, result.UpsertPlan.Entitlements, 2)
	require.Equal(t, "account-space-free", result.UpsertPlan.Entitlements[0].Name)
	require.Nil(t, result.UpsertPlan.Entitlements[0].Limit)
	require.Equal(t, "account-space-plus", result.UpsertPlan.Entitlements[1].Name)
	require.NotNil(t, result.UpsertPlan.Entitlements[1].Limit)
	require.Equal(t, 3, *result.UpsertPlan.Entitlements[1].Limit)
	replacement := result.UpsertPlan.ID
	require.NotEqual(t, uuid.Nil, replacement)
	require.Equal(t, []string{"CONFLICT"}, f.call(t, f.admin, upsert, planInput, &result))
	payload["id"] = uuid.New()
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.admin, upsert, planInput, &result))

	assignmentInput := map[string]any{"plan": replacement, "target": account, "externalRef": "billing-fixture"}
	assignmentVars := map[string]any{"input": assignmentInput}
	baseVars := map[string]any{"id": baseAssignment}
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, assign, assignmentVars, &result))
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, revoke, baseVars, &result), "the account's owner reads it and may not revoke its plan")
	assignmentInput["target"] = uuid.New()
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.member, assign, assignmentVars, &result))
	assignmentInput["target"] = f.space
	// The member can read this space. The plan still must match its type.
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.member, assign, assignmentVars, &result))
	t.Run("a non-member License Manager can assign and revoke a private Space plan", func(t *testing.T) {
		require.Empty(t, f.call(t, f.admin, upsert, map[string]any{
			"input": map[string]any{"name": "Private Space fixture plan", "scope": "SPACE"},
		}, &result))
		input := map[string]any{"input": map[string]any{"plan": result.UpsertPlan.ID, "target": f.space}}
		require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, assign, input, &result))

		_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'license-manager')`, f.outsider)
		require.NoError(t, err)
		require.Empty(t, f.call(t, f.outsider, assign, input, &result))
		assignment := map[string]any{"id": result.AssignPlan.ID}
		var target uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT target_entity_id FROM plan_assignment WHERE id=$1`, result.AssignPlan.ID).Scan(&target))
		require.Equal(t, f.space, target)
		require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.admin, revoke, assignment, &result))

		const visibility = `UPDATE entity_fact SET value=ROW('string',NULL,NULL,$2::text)::authz_scalar
		 WHERE entity_id=$1 AND fact_id='visibility'`
		_, err = f.pool.Exec(ctx, visibility, f.space, "archived")
		require.NoError(t, err)
		// The hosting account admin still reads an archived top-level space's about, so it is refused, not missing.
		require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.admin, assign, input, &result))
		require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.admin, revoke, assignment, &result))
		// That admin also reads the archived space's licence (READ_LICENSE); a user with no role there reads nothing.
		const licence = `query($id:UUID!){node(id:$id){... on Space{planAssignments{id}}}}`
		var read struct {
			Node *struct{ PlanAssignments []struct{ ID uuid.UUID } }
		}
		require.Empty(t, f.call(t, f.admin, licence, map[string]any{"id": f.space}, &read))
		require.NotNil(t, read.Node)
		require.Contains(t, read.Node.PlanAssignments, struct{ ID uuid.UUID }{assignment["id"].(uuid.UUID)})
		var stranger uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Licence','Stranger',$1)->>'user_id')::uuid`,
			uuid.NewString()+"@example.test").Scan(&stranger))
		read.Node = nil
		require.Empty(t, f.call(t, stranger, licence, map[string]any{"id": f.space}, &read))
		require.Nil(t, read.Node)
		_, err = f.pool.Exec(ctx, visibility, f.space, "active")
		require.NoError(t, err)
		require.Empty(t, f.call(t, f.outsider, revoke, assignment, &result))
		require.True(t, result.RevokePlan)
		var remains bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM plan_assignment WHERE id=$1)`, result.AssignPlan.ID).Scan(&remains))
		require.False(t, remains)
	})
	assignmentInput["target"] = account
	assignmentInput["expiresAt"] = time.Now().UTC().Add(time.Hour)
	require.Empty(t, f.call(t, f.member, assign, assignmentVars, &result))
	require.Equal(t, "billing-fixture", result.AssignPlan.ExternalRef)
	expiring := result.AssignPlan.ID
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.member, revoke, baseVars, &result))

	disableBase := map[string]any{"id": basePlan, "name": baseName, "scope": "ACCOUNT", "enabled": false}
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, upsert, map[string]any{"input": disableBase}, &result))
	var enabled bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT enabled FROM license_plan WHERE id=$1`, basePlan).Scan(&enabled))
	require.True(t, enabled)
	require.Empty(t, f.call(t, f.member, revoke, map[string]any{"id": expiring}, &result))

	delete(assignmentInput, "expiresAt")
	require.Empty(t, f.call(t, f.member, assign, assignmentVars, &result))
	permanent := result.AssignPlan.ID
	faults.fail.Store(new("AccountPlanFloorMissing"))
	require.NotEmpty(t, f.call(t, f.member, revoke, baseVars, &result))
	faults.fail.Store(nil)
	require.Empty(t, f.call(t, f.member, revoke, baseVars, &result))
	require.True(t, result.RevokePlan)
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.member, revoke, map[string]any{"id": permanent}, &result))
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.admin, drop, map[string]any{"id": replacement}, &result))

	payload["id"] = replacement
	payload["name"] = "Renamed fixture plan"
	faults.fail.Store(new("AccountPlanFloorMissing"))
	require.NotEmpty(t, f.call(t, f.admin, upsert, planInput, &result))
	faults.fail.Store(nil)
	require.Empty(t, f.call(t, f.admin, upsert, planInput, &result))
	require.Equal(t, replacement, result.UpsertPlan.ID)
	var assignedBy uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT assigned_by FROM plan_assignment WHERE id=$1`, permanent).Scan(&assignedBy))
	require.Equal(t, f.member, assignedBy)
	require.Empty(t, f.call(t, f.admin, upsert, map[string]any{"input": map[string]any{"name": "Unused fixture plan", "scope": "SPACE"}}, &result))
	unused := map[string]any{"id": result.UpsertPlan.ID}
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.member, drop, unused, &result))
	require.Empty(t, f.call(t, f.admin, drop, unused, &result))
	require.True(t, result.DeletePlan)
}

// Licence plans are defined by the Platform Settings Admin only: Content Full Access, which holds platform-wide CRUD,
// neither creates, renames nor deletes one.
func TestLicensingPlansAreNotContentFullAccessOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'settings-admin'),($2,platform_id(),'content-full-access')`, f.admin, f.outsider)
	require.NoError(t, err)
	const upsert = `mutation($input:PlanInput!){upsertPlan(input:$input){id}}`
	const drop = `mutation($id:UUID!){deletePlan(id:$id)}`
	var result struct{ UpsertPlan struct{ ID uuid.UUID } }
	plan := map[string]any{"name": "Settings fixture plan", "scope": "SPACE"}
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, upsert, map[string]any{"input": plan}, &result))
	require.Empty(t, f.call(t, f.admin, upsert, map[string]any{"input": plan}, &result))
	id := result.UpsertPlan.ID
	plan["id"], plan["name"] = id, "Renamed settings fixture plan"
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, upsert, map[string]any{"input": plan}, &result))
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, drop, map[string]any{"id": id}, &result))
	require.Empty(t, f.call(t, f.admin, upsert, map[string]any{"input": plan}, &result))
	require.Empty(t, f.call(t, f.admin, drop, map[string]any{"id": id}, &result))
}
