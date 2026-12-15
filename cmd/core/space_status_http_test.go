package main

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Legacy adminUpdateSpaceVisibility (space.resolver.mutations.ts:197-240): a declared event moves a root space's
// status under ACCOUNT_LICENSE_MANAGE, its subspaces read the root's, and each change is a platform resource audit.
func TestSetSpaceStatusOverHTTP(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	ctx := t.Context()
	var subspace uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,$2,'Status child','{"visibility":"active"}',NULL,$3)`,
		f.space, "status-child-"+uuid.NewString(), f.admin).Scan(&subspace))
	const set = `mutation($id:UUID!,$event:String!){setSpaceStatus(id:$id,event:$event){id status}}`
	var result struct{ SetSpaceStatus struct{ Status string } }
	status := func(id uuid.UUID) *string {
		t.Helper()
		var node struct{ Node *struct{ Status string } }
		require.Empty(t, f.call(t, f.admin, `query($id:UUID!){node(id:$id){... on Space{status}}}`, map[string]any{"id": id}, &node))
		if node.Node == nil {
			return nil
		}
		return &node.Node.Status
	}
	require.Equal(t, "ACTIVE", *status(subspace))

	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.admin, set, map[string]any{"id": f.space, "event": "archive"}, &result),
		"the space's own admin holds no ACCOUNT_LICENSE_MANAGE")
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'license-manager')`, f.outsider)
	require.NoError(t, err)
	require.Empty(t, f.call(t, f.outsider, set, map[string]any{"id": f.space, "event": "archive"}, &result))
	require.Equal(t, "ARCHIVED", result.SetSpaceStatus.Status)
	require.Nil(t, status(subspace), "the archived root's subspace is closed to its admin (platform-level rules only)")
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.outsider, set, map[string]any{"id": f.space, "event": "activate"}, &result),
		"archived is left by restore, not activate")
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.outsider, set, map[string]any{"id": subspace, "event": "archive"}, &result),
		"only a root space takes a status")
	require.Empty(t, f.call(t, f.outsider, set, map[string]any{"id": f.space, "event": "restore"}, &result))
	require.Equal(t, "ACTIVE", result.SetSpaceStatus.Status)
	require.Equal(t, "ACTIVE", *status(subspace), "and open again with its root restored")

	var audits int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE category='platform_resource'
	 AND action='visibility_changed' AND subject_id=$1 AND initiator_id=$2`, f.space, f.outsider).Scan(&audits))
	require.Equal(t, 2, audits, "one audit per change, none for a refusal")
	// Legacy platform.virtualAssistantAccess is ACCESS_VIRTUAL_ASSISTANT on the platform (platform.resolver.fields.ts:147-162),
	// held through the feature-virtual-assistant role: the client reads it from viewer.platformPrivileges.
	t.Run("the feature role grants the platform assistant", func(t *testing.T) {
		const viewer = `query{viewer{platformPrivileges}}`
		access := func(actor uuid.UUID) bool {
			t.Helper()
			var result struct {
				Viewer struct{ PlatformPrivileges []string }
			}
			require.Empty(t, f.call(t, actor, viewer, nil, &result))
			return slices.Contains(result.Viewer.PlatformPrivileges, "ACCESS_VIRTUAL_ASSISTANT")
		}
		require.False(t, access(f.member), "an ordinary user has no assistant")
		_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'feature-virtual-assistant')`, f.member)
		require.NoError(t, err)
		require.True(t, access(f.member), "the feature role grants it")
	})
}
