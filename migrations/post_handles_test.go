package migrations_test

import (
	"context"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

// The legacy importer left every imported form response without a handle (alkem-io/alkemio#2265). Upgrading mints
// each one as the post factory does, from its display name under its parent, and keeps its change time.
func TestUpgradeMintsTheHandlesImportedPostsLack(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	released := fstest.MapFS{}
	for _, pattern := range []string{"0001_initial.up.sql", "*_private_space_preview.up.sql"} {
		names, err := fs.Glob(migrations.FS, pattern)
		require.NoError(t, err)
		require.Len(t, names, 1)
		name := names[0]
		body, err := migrations.FS.ReadFile(name)
		require.NoError(t, err)
		released[name] = &fstest.MapFile{Data: body}
	}
	pool := testkit.EmptyDatabase(t)
	require.NoError(t, migrations.UpFrom(ctx, pool, released))
	var actor, space, form uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph('handle-fixture','handles@test.invalid','Handle','Fixture','Handle Fixture')->>'user_id')::uuid`).Scan(&actor))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'handle-fixture','Handles','{
 "allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, actor).Scan(&space))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Feedback form',p_created_by=>$2),'form','form_response') RETURNING id`,
		space, actor).Scan(&form))
	responses := make([]uuid.UUID, 3)
	for i := range responses {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Response',p_created_by=>$2),'form_response') RETURNING id`,
			form, actor).Scan(&responses[i]))
	}
	// As imported: the first two responses lost their handles and carry an old change time; the third keeps response-2.
	imported := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, `UPDATE entity SET handle=NULL,updated_at=$2 WHERE id=ANY($1)`, responses[:2], imported)
	require.NoError(t, err)

	require.NoError(t, migrations.Up(ctx, pool))
	require.NoError(t, migrations.Check(ctx, pool))
	type row struct {
		Handle    string
		UpdatedAt time.Time
	}
	read := func(id uuid.UUID) (r row) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT coalesce(handle,''),updated_at FROM entity WHERE id=$1`, id).Scan(&r.Handle, &r.UpdatedAt))
		return r
	}
	require.Equal(t, "feedback-form", read(form).Handle, "a post that has a handle keeps it")
	require.Equal(t, "response-2", read(responses[2]).Handle, "a response answered through the API keeps its handle")
	first, second := read(responses[0]), read(responses[1])
	require.Equal(t, []string{"response", "response-1"}, []string{first.Handle, second.Handle},
		"each response is minted under its form beside the handles already taken, the older first")
	require.True(t, imported.Equal(first.UpdatedAt) && imported.Equal(second.UpdatedAt), "minting a handle keeps the change time")
	var missing int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM entity WHERE entity_type='post' AND handle IS NULL`).Scan(&missing))
	require.Zero(t, missing)
}
