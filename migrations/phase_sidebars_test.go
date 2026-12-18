package migrations_test

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

func TestUpgradeCopiesSubspaceSidebarToEveryPhase(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	released := fstest.MapFS{}
	names, err := fs.Glob(migrations.FS, "*.up.sql")
	require.NoError(t, err)
	for _, name := range names {
		if strings.HasSuffix(name, "_subspace_phase_sidebars.up.sql") {
			break
		}
		body, err := migrations.FS.ReadFile(name)
		require.NoError(t, err)
		released[name] = &fstest.MapFile{Data: body}
	}
	pool := testkit.EmptyDatabase(t)
	require.NoError(t, migrations.UpFrom(ctx, pool, released))
	var actor uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph('sidebar-fixture','sidebar@test.invalid','Sidebar','Fixture','Sidebar Fixture')->>'user_id')::uuid`).Scan(&actor))
	var root, child, templateBody uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'sidebar-fixture','Sidebar fixture',
 '{"allow_subspaces":true,"parent_rights_policy":"inherit","visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, actor).Scan(&root))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph($1,'sidebar-child','Sidebar child',
 '{"parent_rights_policy":"inherit","visibility":"active"}',NULL,$2)`, root, actor).Scan(&child))
	require.NoError(t, pool.QueryRow(ctx, `WITH body AS (INSERT INTO template(id,kind,settings) VALUES(
 create_entity_with_profile('template',$1,NULL,'Root template',p_created_by=>$2),'space','{"level":0}') RETURNING id)
 SELECT create_space_graph(body.id,NULL,'Template body','{"parent_rights_policy":"inherit","visibility":"active"}',NULL,$2) FROM body`, root, actor).Scan(&templateBody))
	for _, owner := range []uuid.UUID{root, child, templateBody} {
		_, err := pool.Exec(ctx, `WITH cs AS (INSERT INTO choice_set(owner_entity_id,attribute_type_id)
 SELECT $1,id FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id)
 INSERT INTO choice(choice_set_id,value,sort_order,settings)
 SELECT cs.id,phase.name,phase.rank,phase.settings::jsonb FROM cs CROSS JOIN (VALUES
 ('First',0,'{"sidebar":["search"]}'),('Later',1,'{"visible":false}')) phase(name,rank,settings)`, owner)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `UPDATE space SET settings=settings||'{"subspace_sidebar":["events","about"]}' WHERE id=$1`, owner)
		require.NoError(t, err)
	}
	require.NoError(t, migrations.Up(ctx, pool))
	require.NoError(t, migrations.Check(ctx, pool))
	for owner, want := range map[uuid.UUID][]string{
		child:        {`{"sidebar":["events","about"]}`, `{"sidebar":["events","about"],"visible":false}`},
		root:         {`{"sidebar":["search"]}`, `{"visible":false}`},
		templateBody: {`{"sidebar":["search"]}`, `{"visible":false}`},
	} {
		var phases []string
		require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(c.settings::text ORDER BY c.sort_order)
 FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id WHERE cs.owner_entity_id=$1`, owner).Scan(&phases))
		require.Len(t, phases, len(want))
		for i := range want {
			require.JSONEq(t, want[i], phases[i])
		}
	}
}
