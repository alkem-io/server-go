package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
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
