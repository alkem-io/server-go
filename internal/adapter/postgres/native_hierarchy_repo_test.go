package postgres

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestProjectedDescendantsListsTheSpacesAndRoomsBelowEachRoot(t *testing.T) {
	t.Parallel()
	f, ctx := newActorFactsFixture(t)
	actor := f.actors[0]
	var root, sub, deep, post, comments uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Hierarchy root',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, actor).Scan(&root); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT create_space_graph($1,$2,'Sub',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false}',
 NULL,$3)`, root, "sub-"+uuid.NewString(), actor).Scan(&sub); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT create_space_graph($1,$2,'Deep',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false}',
 NULL,$3)`, sub, "deep-"+uuid.NewString(), actor).Scan(&deep); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Post',NULL,NULL,$2),'text') RETURNING id`, sub, actor).Scan(&post); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Comments',p_created_by=>'00000000-0000-0000-0000-00000000000b'),'comments') RETURNING id`, post).Scan(&comments)
	}))

	bound := app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
	got, err := NewStore(pgscope.New(f.pool), deploymentconfig.DefaultCorePolicy()).NativeHierarchy().ProjectedDescendants(bound, []uuid.UUID{root, sub, deep})
	require.NoError(t, err)
	require.Subset(t, got[root], []uuid.UUID{sub, deep, comments}, "spaces and rooms at any depth, through a post")
	require.NotContains(t, got[root], root, "never the root itself")
	require.NotContains(t, got[root], post, "only space and room identities are room candidates")
	require.Subset(t, got[sub], []uuid.UUID{deep, comments})
	require.NotContains(t, got[sub], root)
	require.NotContains(t, got[deep], sub, "a root's list stays inside its own subtree")
	var types []string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(DISTINCT entity_type) FROM entity WHERE id=ANY($1)`, got[root]).Scan(&types))
	require.Subset(t, []string{"space", "room"}, types)
}

// The hierarchy reads its spaces through the declared types that can hold one and a space's rooms through the declared
// types that can hold one without a space between. Its two upward walks (the anchor's, and the sliding sync's rooms
// below the selected spaces) stop at the root, at a selected space or at the platform: run from the platform and from
// deep entities outside the root, they end there.
func TestHierarchyReadsWalkTheDeclaredPathsAndStopAtThePlatform(t *testing.T) {
	t.Parallel()
	f, ctx := newActorFactsFixture(t)
	actor := f.actors[0]
	store := registeredStore(t, pgscope.New(f.pool))
	require.Subset(t, store.registry.matrixSpacePath, []sqlc.AuthzEntityType{"space", "forum_category", "template"})
	require.NotContains(t, store.registry.matrixSpacePath, sqlc.AuthzEntityType("post"), "a post holds no space")
	require.Subset(t, store.registry.matrixRoomPath, []sqlc.AuthzEntityType{"room", "post", "document"})
	for _, never := range []sqlc.AuthzEntityType{"space", "forum_category", "membership_request"} {
		require.NotContains(t, store.registry.matrixRoomPath, never, "never through a space, never into what holds no room")
	}
	settings := `{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}`
	space := func(parent uuid.UUID, account bool) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,$2,'Walk',$3::jsonb,
 CASE WHEN $4 THEN (SELECT id FROM entity WHERE parent_id=$5 AND entity_type='account') END,$5)`,
			parent, "walk-"+uuid.NewString()[:8], settings, account, actor).Scan(&id))
		return id
	}
	room := func(parent uuid.UUID) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `WITH p AS (INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Walk post',NULL,NULL,$2),'text') RETURNING id)
 INSERT INTO room(id,kind) SELECT create_entity_with_profile('room',p.id,NULL,'Walk room',p_created_by=>$2),'comments' FROM p RETURNING id`,
			parent, actor).Scan(&id))
		return id
	}
	root := space(entity.PlatformID, true)
	sub := space(root, false)
	deep, other := room(sub), room(space(entity.PlatformID, true))
	bound := app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})

	for _, anchor := range []uuid.UUID{entity.PlatformID, other} {
		rows, err := store.HierarchyRoot(bound, actor, root, &anchor)
		require.NoError(t, err)
		require.Len(t, rows, 1, "an anchor outside the root walks up to the platform and is not found")
		require.Equal(t, root, rows[0].ID)
	}
	rows, err := store.HierarchyRoot(bound, actor, root, &deep)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	anchor := rows[slices.IndexFunc(rows, func(n app.HierarchyNode) bool { return !n.IsRoot })]
	require.Equal(t, app.HierarchyNode{ID: deep, SpaceParent: sub, CreatedAt: anchor.CreatedAt, Projected: true, Readable: true, Joined: true}, anchor,
		"the nearest Matrix space above the anchor, through its post")

	below := store.HierarchyBelow(actor)
	spaces, err := below.Spaces(bound, []uuid.UUID{root})
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	require.Equal(t, sub, spaces[0].ID)
	require.Equal(t, root, spaces[0].SpaceParent)
	_, err = below.Rooms(bound, app.HierarchyRoomsQuery{Parents: []uuid.UUID{root, sub}, Limit: 1})
	require.ErrorIs(t, err, domain.ErrInvalid, "the rooms of a space whose hidden spaces were never read are refused")
	_, err = below.Spaces(bound, []uuid.UUID{sub})
	require.NoError(t, err)
	rooms, err := below.Rooms(bound, app.HierarchyRoomsQuery{Parents: []uuid.UUID{root, sub}, Limit: 1})
	require.NoError(t, err)
	require.Len(t, rooms, 1)
	require.Equal(t, deep, rooms[0].ID, "the room below the sub's post, which is the sub's own")
	require.Equal(t, 1, rooms[0].Owner)

	roomsBelow, err := sqlc.New(f.pool).NativeSyncRoomsBelow(ctx, sqlc.NativeSyncRoomsBelowParams{
		Rooms: []uuid.UUID{entity.PlatformID, deep, other}, Spaces: []uuid.UUID{root, sub}})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{deep}, roomsBelow, "the deep room stops at its nearest selected space; the others walk up to the platform")
}
