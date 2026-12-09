package main

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPlatformPromotionOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'content-full-access'),($2,platform_id(),'license-manager')`, f.admin, f.member)
	require.NoError(t, err)
	var space, subspace, pack, vc uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, f.publicBoard).Scan(&space))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,'promotion-subspace','Promotion subspace',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 NULL,$2)`, space, f.admin).Scan(&subspace))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO innovation_pack(id,listed)
 SELECT create_entity_with_profile('innovation_pack',a.id,'test-promote-pack','Test Promote Pack',NULL,NULL,$1),true
 FROM entity a WHERE a.parent_id=$1 AND a.entity_type='account' RETURNING id`, f.admin).Scan(&pack))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph(
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),NULL,
 'Test promote contributor','generic','{}','none',p_created_by=>$1)->>'agent_id')::uuid`, f.admin).Scan(&vc))

	for _, target := range []struct {
		id               uuid.UUID
		name, outputType string
	}{
		{space, "space", "Space"},
		{subspace, "subspace", "Space"},
		{pack, "pack", "InnovationPack"},
		{vc, "virtual_contributor", "Agent"},
	} {
		t.Run(target.name, func(t *testing.T) {
			const mutation = `mutation($id:UUID!,$promote:Boolean!){update:setPromotion(id:$id,promote:$promote){id promote}}`
			query := fmt.Sprintf(`query($id:UUID!){node(id:$id){id ... on %s{promote}}}`, target.outputType)
			type face struct {
				ID      uuid.UUID
				Promote *bool
			}
			vars := map[string]any{"id": target.id, "promote": true}
			var result struct{ Update face }
			read := func(actor uuid.UUID) *bool {
				t.Helper()
				var response struct{ Node *face }
				require.Empty(t, f.call(t, actor, query, vars, &response))
				require.NotNil(t, response.Node)
				require.Equal(t, target.id, response.Node.ID)
				return response.Node.Promote
			}
			require.Equal(t, new(false), read(f.admin))
			require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, mutation, vars, &result))
			require.Empty(t, f.call(t, f.admin, mutation, vars, &result))
			require.Equal(t, face{target.id, new(true)}, result.Update)
			require.Empty(t, f.call(t, f.member, mutation, vars, &result))
			require.Equal(t, new(true), read(f.admin))
			require.Nil(t, read(f.outsider))

			var stored bool
			var audits, distinctOperators int
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT (f.value).boolean_value,
 (SELECT count(*) FROM audit_entry a WHERE a.subject_id=f.entity_id AND a.category='platform_resource'
   AND a.action='promote_changed' AND a.outcome='completed' AND a.payload->>'promote'='true'),
 (SELECT count(DISTINCT a.effective_actor_id) FROM audit_entry a WHERE a.subject_id=f.entity_id
   AND a.action='promote_changed' AND a.initiator_id=a.effective_actor_id)
 FROM entity_fact f WHERE f.entity_id=$1 AND f.fact_id='promote'`, target.id).Scan(&stored, &audits, &distinctOperators))
			require.True(t, stored)
			require.Equal(t, 2, audits)
			require.Equal(t, 2, distinctOperators)
			vars["promote"] = false
			require.Empty(t, f.call(t, f.member, mutation, vars, &result))
			require.Equal(t, new(false), read(f.member))
		})
	}
	var response map[string]any
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.admin,
		`mutation($id:UUID!){setPromotion(id:$id,promote:true){id}}`,
		map[string]any{"id": f.publicBoard}, &response))
}
