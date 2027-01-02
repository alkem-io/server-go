package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

// A space move and the MCP activity scopes walk subspaces through space nodes only, once per
// statement, and each move cleanup statement walks the moved subtree itself; this package's plan guard audits them.
func TestSubspaceWalksReadSpacesOnly(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user := createTestUser(t, ctx, pool, "subspace-walk", "subspace-walk@example.test")
	const facts = `{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}`
	space := func(parent uuid.UUID, handle string, account *uuid.UUID) (id uuid.UUID) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph($1,$2,$2,$3,$4,$5)`, parent, handle, facts, account, user.UserID).Scan(&id))
		return id
	}
	var platform, template uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))
	root, other := space(platform, "subspace-walk", &user.AccountID), space(platform, "subspace-walk-other", &user.AccountID)
	sub := space(root, "subspace-walk-sub", nil)
	deep := space(sub, "subspace-walk-deep", nil)
	// Non-space children: a post in every space, and a space template whose content spaces are no subspaces. Legacy
	// read only Space rows (collaboration.service.ts:256-286) and no activity is recorded in template content, so the
	// MCP scopes leave it out and the MCP answer is unchanged.
	require.NoError(t, pool.QueryRow(ctx, `WITH posts AS (
	  SELECT create_entity_with_profile('post',s,NULL,'Walk post',p_created_by=>$4) FROM unnest(ARRAY[$1,$2,$3]::uuid[]) s
	 ) INSERT INTO template(id,kind) SELECT create_entity_with_profile('template',$1,NULL,'Walk template',p_created_by=>$4),'space'
	 FROM (SELECT count(*) FROM posts) p RETURNING id`, root, sub, deep, user.UserID).Scan(&template))
	space(space(template, "subspace-walk-template-body", nil), "subspace-walk-template-sub", nil)
	request := func(space uuid.UUID) (id uuid.UUID) {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO membership_request(id,kind,actor_id,state,machine)
		 VALUES(create_entity_with_profile('membership_request',$1,NULL,NULL,p_created_by=>$2),'membership_application',$2,'new',
		  (authz_lifecycle_binding('membership_request','membership_application','state')).machine_kind) RETURNING id`,
			space, user.UserID).Scan(&id))
		return id
	}
	pending := request(deep)
	var roles []uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(id) FROM credential
	 WHERE resource_id IN ($1,$2) AND role::authz_relation IN ('member','lead','admin')`, sub, deep).Scan(&roles))
	require.NotEmpty(t, roles)

	store := registeredStore(t, pgscope.New(pool))
	actor := app.WithActor(ctx, app.ActorContext{Requester: user.UserID, Effective: user.UserID})
	bounded, cancel := context.WithTimeout(actor, 10*time.Second)
	defer cancel()
	// Every walk ends at the deepest space; the communities named are the creator's own credentials.
	communities, scopes, err := store.ListMCPCommunityScopes(bounded, []uuid.UUID{root, sub, deep, platform})
	require.NoError(t, err)
	require.Len(t, communities, 3, "the platform holds no space credential")
	require.ElementsMatch(t, []uuid.UUID{root, sub, deep}, []uuid.UUID{communities[0].ID, communities[1].ID, communities[2].ID})
	pair := func(root, scope uuid.UUID) app.MCPActivityScope {
		return app.MCPActivityScope{RootID: root, ScopeID: scope}
	}
	require.ElementsMatch(t, []app.MCPActivityScope{pair(root, root), pair(root, sub), pair(root, deep), pair(sub, sub),
		pair(sub, deep), pair(deep, deep)}, scopes)
	// Each community answers its newest rows across its scopes, every scope pair read once (the plan guard audits it).
	_, err = pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,created_at)
	 SELECT 'seen',$1,x.s,x.s,$2,now()-x.n*interval '1 day' FROM unnest(ARRAY[$2,$3,$4,$4,$3,$4]::uuid[]) WITH ORDINALITY x(s,n)`,
		user.UserID, root, sub, deep)
	require.NoError(t, err)
	for _, excerpts := range []bool{false, true} {
		newest, err := store.ListMCPCommunityActivity(bounded, app.MCPCommunityActivityQuery{Roots: []uuid.UUID{root, sub, deep},
			Scopes: scopes, Since: time.Now().AddDate(-1, 0, 0), PerRoot: 2, WithExcerpts: excerpts})
		require.NoError(t, err)
		days := map[uuid.UUID][]int{}
		for root, window := range newest {
			for _, row := range window.Rows {
				days[root] = append(days[root], int(time.Since(row.CreatedAt).Hours()/24))
			}
		}
		require.Equal(t, map[uuid.UUID][]int{root: {1, 2}, sub: {2, 3}, deep: {3, 4}}, days, "excerpts: %t", excerpts)
	}
	credentials := func(holders []app.SpaceMoveRoleHolder) []uuid.UUID {
		held := make([]uuid.UUID, len(holders))
		for i, holder := range holders {
			held[i] = holder.Credential
		}
		return held
	}
	require.NoError(t, store.WithTx(bounded, func(ctx context.Context, tx app.Transaction) error {
		repo := tx.SpaceWrites()
		_, err := repo.SpaceMovePlacement(ctx, platform, other)
		require.ErrorIs(t, err, domain.ErrNotFound)
		placement, err := repo.SpaceMovePlacement(ctx, sub, other)
		require.NoError(t, err)
		require.Equal(t, 1, placement.SubtreeHeight)
		holders, err := repo.SpaceMoveRoleHolders(ctx, sub, placement.DestinationRoot, true, false)
		require.NoError(t, err)
		require.ElementsMatch(t, roles, credentials(holders))
		for _, from := range []uuid.UUID{platform, sub, deep} { // the cleanup walks end from the platform too
			requests, err := repo.SpaceMovePendingRequests(ctx, from, true)
			require.NoError(t, err)
			require.Len(t, requests, 1)
			require.Equal(t, pending, requests[0].ID)
		}
		requests, err := repo.SpaceMovePendingRequests(ctx, sub, false)
		require.NoError(t, err)
		require.Empty(t, requests)
		return nil
	}))

	// Read committed: a same-root, same-depth move commits a subspace under the moved space after the placement is read
	// and before the moved space leaves its root. The cleanup sees it, as either serial order would, because each
	// cleanup statement walks the subtree as it stands when it runs.
	moved, sibling := space(root, "subspace-walk-moved", nil), space(root, "subspace-walk-sibling", nil)
	late := space(sibling, "subspace-walk-late", nil)
	lateRequest := request(late)
	var lateRoles []uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(id) FROM credential
	 WHERE resource_id IN ($1,$2) AND role::authz_relation IN ('member','lead','admin')`, moved, late).Scan(&lateRoles))
	require.NoError(t, store.WithTx(bounded, func(ctx context.Context, tx app.Transaction) error {
		repo := tx.SpaceWrites()
		placement, err := repo.SpaceMovePlacement(ctx, moved, other)
		require.NoError(t, err)
		require.Zero(t, placement.SubtreeHeight)
		requests, err := repo.SpaceMovePendingRequests(ctx, moved, true) // the set as it stood at placement
		require.NoError(t, err)
		require.Empty(t, requests)
		require.NoError(t, store.WithTx(bounded, func(ctx context.Context, concurrent app.Transaction) error {
			return concurrent.SpaceWrites().ReparentSpace(ctx, late, sibling, moved)
		}))
		require.NoError(t, repo.ReparentSpace(ctx, moved, root, other))
		requests, err = repo.SpaceMovePendingRequests(ctx, moved, true)
		require.NoError(t, err)
		require.Len(t, requests, 1)
		require.Equal(t, lateRequest, requests[0].ID)
		holders, err := repo.SpaceMoveRoleHolders(ctx, moved, placement.DestinationRoot, true, false)
		require.NoError(t, err)
		require.ElementsMatch(t, lateRoles, credentials(holders))
		return nil
	}))
}
