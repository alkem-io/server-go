package graphql_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestWave2DashboardActivityHTTP(t *testing.T) {
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	ids := make([]uuid.UUID, 4)
	for i, actor := range []uuid.UUID{f.member, f.admin, f.admin, f.admin} {
		ids[i] = uuid.New()
		_, err := f.pool.Exec(ctx, `INSERT INTO activity(id,type,actor_id,subject_id,scope_id,root_id,visibility,created_at)
		 VALUES($1,$2,$3,$4,$4,$5,$6,now())`, ids[i], []string{"seen", "seen", "excluded", "seen"}[i], actor, f.first, f.space, i != 3)
		require.NoError(t, err)
	}
	// Scope READ stays separate from membership: the user's own activity is in a child space.
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,'member',$2,$1)`, f.member, f.first)
	require.NoError(t, err)
	const query = `query V2DashboardActivity($mine:Boolean,$space:UUID,$after:String){
	 activity(mine:$mine,space:$space,roles:["member"],excludeTypes:["excluded"],first:1,after:$after){
	  edges{node{id actor{id about{displayName}} subject{id entityType ... on Space{about{displayName}}} space{id url}}}
	  pageInfo{hasNextPage endCursor}
	 }
	}`
	read := func(caller uuid.UUID, variables map[string]any) struct {
		Edges []struct {
			Node struct {
				ID                    uuid.UUID
				Actor, Subject, Space *struct{ ID uuid.UUID }
			}
		}
		PageInfo struct {
			HasNextPage bool
			EndCursor   string
		}
	} {
		t.Helper()
		result := f.do(t, caller, query, variables)
		require.Empty(t, result.Errors)
		var page struct {
			Edges []struct {
				Node struct {
					ID                    uuid.UUID
					Actor, Subject, Space *struct{ ID uuid.UUID }
				}
			}
			PageInfo struct {
				HasNextPage bool
				EndCursor   string
			}
		}
		require.NoError(t, json.Unmarshal(result.Data["activity"], &page))
		return page
	}
	first := read(f.member, nil)
	require.Len(t, first.Edges, 1)
	require.True(t, first.PageInfo.HasNextPage)
	require.Equal(t, ids[1], first.Edges[0].Node.ID)
	require.Equal(t, f.admin, first.Edges[0].Node.Actor.ID)
	require.Equal(t, f.first, first.Edges[0].Node.Space.ID)
	require.Equal(t, f.first, first.Edges[0].Node.Subject.ID)
	second := read(f.member, map[string]any{"after": first.PageInfo.EndCursor})
	require.Len(t, second.Edges, 1)
	require.Equal(t, ids[0], second.Edges[0].Node.ID)
	require.False(t, second.PageInfo.HasNextPage)
	mine := read(f.member, map[string]any{"mine": true})
	require.Len(t, mine.Edges, 1)
	require.Equal(t, ids[0], mine.Edges[0].Node.ID)
	denied := read(f.stranger, map[string]any{"space": f.space})
	require.Empty(t, denied.Edges)
	// a readable scope does not admit an activity about a private subject.
	_, err = f.pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id)
		VALUES('seen',$1,$2,$3,$4)`, f.admin, f.foreign, f.first, f.space)
	require.NoError(t, err)
	masked := read(f.member, nil)
	require.Empty(t, masked.Edges)
	require.True(t, masked.PageInfo.HasNextPage)
	require.NotEmpty(t, masked.PageInfo.EndCursor)
	continuation := read(f.member, map[string]any{"after": masked.PageInfo.EndCursor})
	require.Len(t, continuation.Edges, 1)
	require.Equal(t, ids[1], continuation.Edges[0].Node.ID)
}

func TestWave2SpaceStorageHTTP(t *testing.T) {
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `UPDATE storage_bucket SET max_file_size=123456, allowed_mime='{image/png}', quota_bytes=654321 WHERE entity_id=$1`, f.space)
	require.NoError(t, err)
	const storageQuery = `query($id:UUID!){node(id:$id){... on Space{storage{maxFileSize allowedMimeTypes quotaBytes usedBytes can{upload}}}}}`
	storage := f.do(t, f.admin, storageQuery, map[string]any{"id": f.space})
	require.Empty(t, storage.Errors)
	require.JSONEq(t, `{"storage":{"maxFileSize":123456,"allowedMimeTypes":["image/png"],"quotaBytes":654321,"usedBytes":0,"can":{"upload":true}}}`, string(storage.Data["node"]))
	_, err = f.pool.Exec(ctx, `DELETE FROM storage_bucket WHERE entity_id=$1`, f.first)
	require.NoError(t, err)
	inherited := f.do(t, f.subAdmin, storageQuery, map[string]any{"id": f.first})
	require.Empty(t, inherited.Errors)
	require.JSONEq(t, string(storage.Data["node"]), string(inherited.Data["node"]))
	hidden := f.do(t, f.stranger, storageQuery, map[string]any{"id": f.space})
	require.Empty(t, hidden.Errors)
	require.JSONEq(t, `{"storage":null}`, string(hidden.Data["node"]))
}
