package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestPostTransferStatementsReadByKey(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user := createTestUser(t, ctx, pool, "transfer-plan", "transfer-plan@example.test")
	var post, scope uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'transfer-destination','Transfer destination',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',$1,$2)`,
		user.AccountID, user.UserID).Scan(&scope))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,allowed_response_types,response_policy)
 SELECT create_entity_with_profile('post',$1,NULL,'Transfer post',NULL,NULL,$2),'text',ARRAY['collabora_document'],'{"allowed_document_types":["office_text"]}'
 RETURNING id`, scope, user.UserID).Scan(&post))
	_, err := pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id)
 SELECT 'callout-post-created',$1,$1,platform_id(),platform_id() FROM generate_series(1,1024)`, user.UserID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id)
 VALUES ('callout-post-created',$1,$2,platform_id(),platform_id())`, user.UserID, post)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `ANALYZE activity`)
	require.NoError(t, err)
	actor := app.WithActor(ctx, app.ActorContext{Requester: user.UserID, Effective: user.UserID})
	view := beginFixtureView(t, actor, pool)
	state, err := sqlc.New(view.View).PostWriteState(actor, sqlc.PostWriteStateParams{ID: post, Privileges: []string{"READ"}})
	require.NoError(t, err)
	require.Len(t, state, 1)
	require.NoError(t, view.Commit(actor))
	q := sqlc.New(pool)
	gate, err := q.PostTransferChecks(ctx, sqlc.PostTransferChecksParams{Post: post, Destination: scope, Kind: sqlc.AuthzEntityKindText})
	require.NoError(t, err)
	require.True(t, gate.Eligible)
	require.False(t, gate.Entitled)
	require.NoError(t, q.RescopeMovedPostActivity(ctx, sqlc.RescopeMovedPostActivityParams{Post: post, Scope: scope, Root: scope}))
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM activity WHERE subject_id=$1 AND scope_id=$2 AND root_id=$2`, post, scope).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM activity
 WHERE subject_id=$1 AND scope_id=platform_id() AND root_id=platform_id()`, user.UserID).Scan(&count))
	require.Equal(t, 1024, count)
}
