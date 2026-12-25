package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Account usage reports every counted entitlement, at limit 0 where no plan grants it, as legacy's account licence carried
// every entitlement row (account.host.service.ts:69-118) and counted each Space under its effective tier
// (license.entitlement.usage.service.ts:74-89,115-152). A Space upgraded to Premium on an account with only a Free
// allowance is one of zero Premium Spaces, not missing from every count.
func TestAccountUsageCountsEveryTierOverHTTP(t *testing.T) {
	f := newDocumentFixture(t)
	ctx := t.Context()
	var owner, account, space uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid
 FROM create_user_graph(NULL,$1,'Tier','Owner','Tier owner') g`, "tiers-"+uuid.NewString()+"@example.test").Scan(&owner, &account))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Upgraded','{"allow_subspaces":false,"allow_callouts":true,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 $2,$3)`, "upgraded-"+uuid.NewString(), account, owner).Scan(&space))
	_, err := f.pool.Exec(ctx, `DELETE FROM plan_assignment WHERE target_entity_id=ANY($1)`, []uuid.UUID{account, space})
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `WITH plans AS (
 INSERT INTO license_plan(name,scope) VALUES('Tier allowance','account'),('Tier free','space'),('Tier plus','space'),('Tier premium','space')
 RETURNING id,name,scope
), grants AS (
 INSERT INTO plan_entitlement(plan_id,entitlement,quantity)
 SELECT id,CASE name WHEN 'Tier allowance' THEN 'account-space-free' WHEN 'Tier free' THEN 'space-free' WHEN 'Tier plus' THEN 'space-plus'
  ELSE 'space-premium' END,CASE WHEN scope='account' THEN 3 END FROM plans
)
INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,CASE WHEN scope='account' THEN $1::uuid ELSE $2::uuid END FROM plans`, account, space)
	require.NoError(t, err)

	var data struct {
		Node struct {
			Account struct {
				Entitlements []struct {
					Name         string
					Limit, Usage *int
				}
			}
		}
	}
	require.Empty(t, f.call(t, owner, `query($id:UUID!){node(id:$id){... on User{account{entitlements{name limit usage}}}}}`,
		map[string]any{"id": owner}, &data))
	got := map[string][2]int{}
	for _, e := range data.Node.Account.Entitlements {
		// no plan grants the assistant token allowance: absent, so the assistant budget keeps its default
		require.NotEqual(t, "account-ai-assistant-tokens-month", e.Name)
		if e.Limit != nil && e.Usage != nil {
			got[e.Name] = [2]int{*e.Limit, *e.Usage}
		}
	}
	// limit and usage per entitlement; the upgraded Space leaves the Free count and is one of zero Premium Spaces
	for name, want := range map[string][2]int{"account-space-free": {3, 0}, "account-space-plus": {0, 0}, "account-space-premium": {0, 1},
		"account-virtual-contributor": {0, 0}, "account-innovation-hub": {0, 0}, "account-innovation-pack": {0, 0}} {
		usage, reported := got[name]
		require.True(t, reported, "%s is not reported", name)
		require.Equal(t, want, usage, name)
	}
}
