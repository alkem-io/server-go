package postgres_test

import (
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// A save and the activities of the editor connections it carries commit together, each attributed to its editor,
// in a transaction bound as the core service actor; a later connection of the same editor records again, and a refused
// save records nothing.
func TestCollaborationSaveRecordsItsEditors(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	_, err := pool.Exec(ctx, "ANALYZE public.attribute_type")
	require.NoError(t, err)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	users := publicationUsers(t, pool, 2)
	editorA, editorB := users[0], users[1]
	var space, callout, board, bare uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := pgscope.SetActorContext(ctx, tx, app.ActingIdentity{Requester: editorA, Effective: editorA}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT set_write_actor($1)`, editorA); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'edit-keys','Edit keys',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 p_account=>(SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),p_created_by=>$1)`, editorA).Scan(&space); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind) VALUES(create_entity_with_profile('post',$1,NULL,'Callout',p_created_by=>$2),'document')
 RETURNING id`, space, editorA).Scan(&callout); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'published')::authz_scalar
 WHERE entity_id=$1 AND fact_id='draft_filter'`, callout); err != nil {
			return err
		}
		for _, into := range []*uuid.UUID{&board, &bare} {
			if err := tx.QueryRow(ctx, `INSERT INTO document(id,doc_type) VALUES(create_entity_with_profile('document',$1,NULL,'Board',
 p_created_by=>$2,p_doc_type=>'excalidraw'),'excalidraw') RETURNING id`, callout, editorA).Scan(into); err != nil {
				return err
			}
		}
		hash := sha256.Sum256(board[:])
		_, err := tx.Exec(ctx, `WITH stored AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,36,true) RETURNING content_hash),
 attached AS (INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by)
  SELECT gen_random_uuid(),entity_bucket($3),content_hash,'image/png',36,'board.png','{"format":"image/png","format_version":1}',$4 FROM stored RETURNING id)
 UPDATE document SET content_file_id=(SELECT id FROM attached) WHERE id=$3`, hash[:], postgres.BlobNameForTest(board.String()), board, editorA)
		return err
	}))
	system, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	saveCtx := app.WithActor(ctx, app.ActorContext{Requester: system, Effective: system})

	require.ErrorIs(t, store.SaveCollaborationDocument(saveCtx, bare, 1, []uuid.UUID{editorB}), domain.ErrNotFound)
	require.NoError(t, store.SaveCollaborationDocument(saveCtx, board, 1, []uuid.UUID{editorA, editorB}))
	require.NoError(t, store.SaveCollaborationDocument(saveCtx, board, 2, []uuid.UUID{editorA})) // A's second connection

	rows, err := pool.Query(ctx, `SELECT (payload#>>'{attribution,effective}')::uuid,(payload->>'subject_id')::uuid,
 (SELECT content_version FROM document WHERE id=$1) FROM outbox WHERE kind='activity.whiteboard.framing.content.modified.v1'`, bare)
	require.NoError(t, err)
	type recorded struct {
		Actor, Subject uuid.UUID
		BareVersion    int64
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByPos[recorded])
	require.NoError(t, err)
	require.ElementsMatch(t, []recorded{{editorA, board, 0}, {editorB, board, 0}, {editorA, board, 0}}, got,
		"each save records every editor connection it carries, attributed to its editor; the refused save neither saves nor records")
}
