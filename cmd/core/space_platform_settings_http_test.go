package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

// Legacy client spaceListMapper.ts canEditPlatformSettings: the platform admin spaces list shows a space's platform
// settings action to the holders of ACCOUNT_LICENSE_MANAGE on that space (#188). The page reads it as the space's own
// can flag, so the list asks one privilege per space instead of every privilege of every listed space.
func TestSpaceEditPlatformSettingsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	// the platform admin spaces list's selection (client platformAdminSpacesList.v2.graphql)
	const list = `query{spaces(filter:{depths:[0],status:[ACTIVE,DEMO,INACTIVE]},order:NEWEST,first:500){
	 edges{node{id can{delete editPlatformSettings}}}}}`
	type can struct{ Delete, EditPlatformSettings bool }
	listed := func(actor uuid.UUID) *can {
		t.Helper()
		var result struct {
			Spaces struct {
				Edges []struct {
					Node struct {
						ID  uuid.UUID
						Can can
					}
				}
			}
		}
		require.Empty(t, f.call(t, actor, list, nil, &result))
		for _, edge := range result.Spaces.Edges {
			if edge.Node.ID == f.space {
				return &edge.Node.Can
			}
		}
		return nil
	}
	node := func(actor uuid.UUID) *can {
		t.Helper()
		var result struct{ Node *struct{ Can can } }
		require.Empty(t, f.call(t, actor, `query($id:UUID!){node(id:$id){... on Space{can{delete editPlatformSettings}}}}`,
			map[string]any{"id": f.space}, &result))
		if result.Node == nil {
			return nil
		}
		return &result.Node.Can
	}

	admin := listed(f.admin)
	require.NotNil(t, admin)
	require.False(t, admin.EditPlatformSettings, "the space's own admin holds no ACCOUNT_LICENSE_MANAGE")
	require.True(t, admin.Delete, "can.delete stays the space admin's own flag")

	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'license-manager')`, f.outsider)
	require.NoError(t, err)
	manager := listed(f.outsider)
	require.NotNil(t, manager)
	require.True(t, manager.EditPlatformSettings, "the licence manager holds ACCOUNT_LICENSE_MANAGE on every space")
	require.Equal(t, manager, node(f.outsider), "the node answers as the list")

	for _, signedOut := range []*can{node(entity.AnonymousActorID), listed(entity.AnonymousActorID)} {
		require.NotNil(t, signedOut, "an active space's face is public")
		require.False(t, signedOut.EditPlatformSettings, "signed out holds no ACCOUNT_LICENSE_MANAGE")
	}
}
